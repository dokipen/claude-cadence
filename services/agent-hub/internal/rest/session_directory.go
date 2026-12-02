package rest

// sessionDirectory keeps agent-to-agent discovery and messaging from fanning
// listSessions out to every online agent on every request (issue #741):
//
//   - Discovery (GET /api/v1/agent-sessions) shares one fan-out between
//     concurrent callers (singleflight) and reuses its result for
//     agentSessionsCacheTTL.
//   - Messaging (POST /api/v1/sessions/{id}/messages) resolves the target and
//     sender through a session-to-agent index and lists sessions only on the
//     agents that index names. A miss or a stale entry falls back to the full
//     fan-out, which refreshes the index.
//
// Both are invalidated by agent identity: the cache records which connection
// (*hub.ConnectedAgent) was online under each name when it was filled, and
// the index records the connection each session was seen on. A disconnect,
// reconnect or reap changes that identity, so neither ever answers for an
// agent connection that is gone. Delivery itself always acts on a fresh
// listSessions answer, never on cached state.

import (
	"context"
	"sync"
	"time"

	"github.com/dokipen/claude-cadence/services/agent-hub/internal/hub"
	"golang.org/x/sync/singleflight"
)

// agentSessionsCacheTTL is how long a discovery fan-out result is reused.
// Short enough that state and waiting_for_input stay current for polling
// callers; long enough to collapse bursts of discovery calls.
const agentSessionsCacheTTL = 2 * time.Second

// agentStamp identifies the agent connections a result was gathered from.
// It maps agent name to the connection registered under that name, or nil
// when that agent is not online.
type agentStamp map[string]*hub.ConnectedAgent

func (a agentStamp) equal(b agentStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for name, conn := range a {
		if other, ok := b[name]; !ok || other != conn {
			return false
		}
	}
	return true
}

// cachedDiscovery is one discovery fan-out result.
type cachedDiscovery struct {
	at      time.Time
	stamp   agentStamp
	results []agentSessionsResult
	errs    []agentFanOutError
}

type sessionDirectory struct {
	h   *hub.Hub
	ttl time.Duration
	// deadline bounds a discovery fan-out.
	deadline time.Duration
	now      func() time.Time
	sf       singleflight.Group

	mu     sync.Mutex
	cached *cachedDiscovery
	// bySession maps session ID to every agent connection that last reported
	// it. An ID held by more than one agent is ambiguous and never resolved
	// from the index. byAgent is the reverse (agent name -> its session IDs),
	// so an agent's entries can be replaced or dropped.
	bySession map[string]map[string]*hub.ConnectedAgent
	byAgent   map[string]map[string]struct{}
	// pins maps session ID to the name of the agent that first reported it
	// alone (#739). Another agent that later reports the same ID is a
	// foreign claimant: it is never indexed for that ID, and messaging to or
	// from the ID is refused while the claim stands. A pin outlives its
	// owner going offline or reconnecting under the same name, which is
	// exactly when a rogue claim would otherwise be the only one heard. It
	// is released when the owner answers without the session, or when the
	// owner is no longer registered with the hub. Pins are in memory, so a
	// hub restart clears them; the first agent to report an ID after that is
	// trusted (or nobody, if two report it at once).
	pins map[string]string
}

func newSessionDirectory(h *hub.Hub) *sessionDirectory {
	return &sessionDirectory{
		h:         h,
		ttl:       agentSessionsCacheTTL,
		deadline:  listAllSessionsDeadline,
		now:       time.Now,
		bySession: make(map[string]map[string]*hub.ConnectedAgent),
		byAgent:   make(map[string]map[string]struct{}),
		pins:      make(map[string]string),
	}
}

// stamp snapshots the current agent connections: name -> the online
// connection, or nil when that agent is registered but offline.
func (d *sessionDirectory) stamp() agentStamp {
	agents := d.h.List()
	s := make(agentStamp, len(agents))
	for _, info := range agents {
		var conn *hub.ConnectedAgent
		if a, ok := d.h.Get(info.Name); ok && a.Status() == hub.StatusOnline {
			conn = a
		}
		s[info.Name] = conn
	}
	return s
}

// discover returns every online agent's sessions, from the cache when it is
// fresh and the agent set is unchanged, otherwise from one fan-out shared by
// all concurrent callers. Callers must not modify the returned slices.
//
// A caller that joins an in-flight fan-out gets its result even if an agent
// connected after it started; the next call sees the changed stamp.
func (d *sessionDirectory) discover(ctx context.Context) ([]agentSessionsResult, []agentFanOutError) {
	stamp := d.stamp()
	d.mu.Lock()
	if c := d.cached; c != nil && d.now().Sub(c.at) < d.ttl && c.stamp.equal(stamp) {
		d.mu.Unlock()
		return c.results, c.errs
	}
	d.mu.Unlock()

	ch := d.sf.DoChan("discover", func() (any, error) {
		// Detached from the leading caller: a caller that goes away must not
		// fail the fan-out for everyone sharing it. It is still bounded by
		// d.deadline (listAllSessionsDeadline).
		start := d.now()
		fo := fanOutListSessions(context.WithoutCancel(ctx), d.h, fanOutOptions{deadline: d.deadline})
		d.record(fo.results, fo.complete())
		c := &cachedDiscovery{at: start, stamp: stamp, results: fo.results, errs: fo.errs}
		d.mu.Lock()
		if fo.timedOut {
			d.cached = nil // a partial result is not worth reusing
		} else {
			d.cached = c
		}
		d.mu.Unlock()
		return c, nil
	})
	select {
	case r := <-ch:
		c := r.Val.(*cachedDiscovery)
		return c.results, c.errs
	case <-ctx.Done():
		return nil, []agentFanOutError{}
	}
}

// locate finds the sessions with the given IDs. When the index resolves
// every ID to exactly one online agent, only those agents are asked; any ID
// not found there (or not indexed, or ambiguous) is then looked for on the
// remaining agents, all of which are waited for so that a duplicate claim is
// always seen (#739). The returned results come from live listSessions
// calls, never from the discovery cache.
//
// An index hit asks only the indexed owner, so a second agent that starts
// claiming an ID after it was indexed is not seen until the next fan-out;
// it is never asked to verify or deliver in the meantime. A claim on an ID
// pinned to another agent is never indexed (see pins), so an index hit
// cannot land on a foreign claimant either.
func (d *sessionDirectory) locate(ctx context.Context, deadline time.Duration, ids ...string) ([]agentSessionsResult, []agentFanOutError) {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	var (
		results []agentSessionsResult
		errs    []agentFanOutError
		asked   []string
	)
	agents, ok := d.lookup(ids)
	if ok {
		fo := fanOutListSessions(ctx, d.h, fanOutOptions{deadline: deadline, agents: agents})
		d.record(fo.results, false) // a subset of agents: never sets pins
		if allFound(fo.results, ids) {
			return fo.results, nil
		}
		// Stale entry: the session moved or ended, or the agent failed. Keep
		// what was learned and ask only the agents not asked yet.
		results, errs, asked = fo.results, fo.errs, agents
		if ctx.Err() != nil {
			return results, errs
		}
	}

	// Never stop this fan-out early: an ID reported by more than one agent
	// must be seen on all of them so the caller can refuse it, even when the
	// duplicate answers last (#739). A rogue agent that wins the race would
	// otherwise receive a message meant for a session it does not host. A
	// hung agent costs at most one listAllSessionsTimeout here.
	fo := fanOutListSessions(ctx, d.h, fanOutOptions{deadline: deadline, exclude: asked})
	all := append(results, fo.results...)
	allErrs := append(errs, fo.errs...)
	// Record the targeted and fallback answers together: between them every
	// agent was asked once, so the batch is complete when neither part
	// failed, and a duplicate split across the two is still seen as one.
	d.record(all, len(allErrs) == 0 && !fo.timedOut)
	return all, allErrs
}

// lookup returns the distinct agents the index holds for ids, or ok=false if
// any ID is unindexed, ambiguous, not pinned to its indexed agent, or indexed
// on a connection that is no longer the online one for that name. The hub is
// consulted outside d.mu.
//
// Pins are set only from complete fan-outs, so while some registered agent
// is offline (until agent_ttl reaps it) or hung, newly seen sessions stay
// unpinned and every message to them takes the full fan-out, waiting up to
// listAllSessionsTimeout for a hung agent. That is the price of never
// trusting an owner learned while another agent was not heard from.
func (d *sessionDirectory) lookup(ids []string) (agents []string, ok bool) {
	type hit struct {
		name string
		conn *hub.ConnectedAgent
	}
	hits := make([]hit, 0, len(ids))
	d.mu.Lock()
	for _, id := range ids {
		owners := d.bySession[id]
		if len(owners) != 1 {
			d.mu.Unlock()
			return nil, false
		}
		for name, conn := range owners {
			// Only a pinned owner is trusted on an index hit. An unpinned
			// entry was learned from an incomplete fan-out, where the real
			// owner may not have been heard; it goes through the full
			// fan-out, which sees any duplicate.
			if d.pins[id] != name {
				d.mu.Unlock()
				return nil, false
			}
			hits = append(hits, hit{name, conn})
		}
	}
	d.mu.Unlock()

	live := d.stamp()
	seen := make(map[string]bool, len(hits))
	for _, e := range hits {
		if conn := live[e.name]; conn == nil || conn != e.conn {
			d.prune(live)
			return nil, false
		}
		if !seen[e.name] {
			seen[e.name] = true
			agents = append(agents, e.name)
		}
	}
	return agents, true
}

// record replaces each answering agent's index entries with the sessions it
// just reported, and drops entries for agents no longer online. Results
// from a connection that has since gone away are ignored.
//
// It also maintains pins. Releases are applied before new pins, so a session
// that its owner no longer reports can be claimed by another agent in the
// same batch. New pins are set only when complete is true: every registered
// agent answered (none offline, failed or timed out). Otherwise the real
// owner may simply not have been heard, and the only reporter could be a
// rogue. An unpinned ID reported by several agents in one batch is pinned to
// none of them.
func (d *sessionDirectory) record(results []agentSessionsResult, complete bool) {
	live := d.stamp()
	d.mu.Lock()
	defer d.mu.Unlock()

	valid := results[:0:0]
	for _, res := range results {
		if conn := live[res.agentName]; conn != nil && conn == res.agent {
			valid = append(valid, res)
		}
	}
	// Pass 1: an owner that answered without a pinned session releases it.
	for _, res := range valid {
		reported := make(map[string]bool, len(res.sessions))
		for _, s := range res.sessions {
			reported[s.ID] = true
		}
		for id, owner := range d.pins {
			if owner == res.agentName && !reported[id] {
				delete(d.pins, id)
			}
		}
	}
	// Pass 2: in a complete batch, pin IDs reported by exactly one agent.
	if complete && len(valid) == len(results) {
		reporters := make(map[string]int)
		for _, res := range valid {
			for _, s := range res.sessions {
				reporters[s.ID]++
			}
		}
		for _, res := range valid {
			for _, s := range res.sessions {
				if _, pinned := d.pins[s.ID]; !pinned && reporters[s.ID] == 1 {
					d.pins[s.ID] = res.agentName
				}
			}
		}
	}

	for _, res := range results {
		d.dropAgentLocked(res.agentName)
		if conn := live[res.agentName]; conn == nil || conn != res.agent {
			continue // disconnected or replaced while answering
		}
		ids := make(map[string]struct{}, len(res.sessions))
		for _, s := range res.sessions {
			if owner, pinned := d.pins[s.ID]; pinned && owner != res.agentName {
				continue // foreign claim: never index it
			}
			owners := d.bySession[s.ID]
			if owners == nil {
				owners = make(map[string]*hub.ConnectedAgent, 1)
				d.bySession[s.ID] = owners
			}
			owners[res.agentName] = res.agent
			ids[s.ID] = struct{}{}
		}
		d.byAgent[res.agentName] = ids
	}
	d.pruneLocked(live)
}

// prune drops entries for agents that are not online in live.
func (d *sessionDirectory) prune(live agentStamp) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneLocked(live)
}

func (d *sessionDirectory) pruneLocked(live agentStamp) {
	for name := range d.byAgent {
		if live[name] == nil {
			d.dropAgentLocked(name)
		}
	}
	// Pins survive an owner going offline, but not its removal from the hub.
	for id, owner := range d.pins {
		if _, registered := live[owner]; !registered {
			delete(d.pins, id)
		}
	}
}

// foreignClaim reports the first of ids that results show on an agent other
// than the one it is pinned to, with the pinned owner and the claimant.
func (d *sessionDirectory) foreignClaim(results []agentSessionsResult, ids ...string) (id, owner, claimant string, found bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, want := range ids {
		pinned, ok := d.pins[want]
		if !ok {
			continue
		}
		for _, res := range results {
			if res.agentName == pinned {
				continue
			}
			for _, s := range res.sessions {
				if s.ID == want {
					return want, pinned, res.agentName, true
				}
			}
		}
	}
	return "", "", "", false
}

// pinOwner returns the agent session id is pinned to, if any.
func (d *sessionDirectory) pinOwner(id string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	owner, ok := d.pins[id]
	return owner, ok
}

// dropAgentLocked removes every index entry for the named agent.
func (d *sessionDirectory) dropAgentLocked(name string) {
	for id := range d.byAgent[name] {
		if owners, ok := d.bySession[id]; ok {
			delete(owners, name)
			if len(owners) == 0 {
				delete(d.bySession, id)
			}
		}
	}
	delete(d.byAgent, name)
}

// indexLen is the number of indexed session IDs (for tests).
func (d *sessionDirectory) indexLen() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.bySession)
}

// allFound reports whether every id appears in results.
func allFound(results []agentSessionsResult, ids []string) bool {
	for _, id := range ids {
		if _, s := findSession(results, id); s == nil {
			return false
		}
	}
	return true
}
