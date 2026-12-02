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

// indexEntry records which agent connection reported a session.
type indexEntry struct {
	agentName string
	agent     *hub.ConnectedAgent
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
	now func() time.Time
	sf  singleflight.Group

	mu     sync.Mutex
	cached *cachedDiscovery
	// bySession maps session ID to the agent that last reported it; byAgent
	// is the reverse, so an agent's entries can be replaced or dropped.
	bySession map[string]indexEntry
	byAgent   map[string]map[string]struct{}
}

func newSessionDirectory(h *hub.Hub) *sessionDirectory {
	return &sessionDirectory{
		h:         h,
		ttl:       agentSessionsCacheTTL,
		now:       time.Now,
		bySession: make(map[string]indexEntry),
		byAgent:   make(map[string]map[string]struct{}),
	}
}

// stamp snapshots the current agent connections.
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

// current reports whether conn is still the online connection for name.
func (d *sessionDirectory) current(name string, conn *hub.ConnectedAgent) bool {
	a, ok := d.h.Get(name)
	return ok && a == conn && a.Status() == hub.StatusOnline
}

// discover returns every online agent's sessions, from the cache when it is
// fresh and the agent set is unchanged, otherwise from one fan-out shared by
// all concurrent callers. Callers must not modify the returned slices.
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
		// listAllSessionsDeadline.
		start := d.now()
		fo := fanOutListSessions(context.WithoutCancel(ctx), d.h, fanOutOptions{deadline: listAllSessionsDeadline})
		d.record(fo.results)
		c := &cachedDiscovery{at: start, stamp: stamp, results: fo.results, errs: fo.errs}
		d.mu.Lock()
		d.cached = c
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

// locate finds the sessions with the given IDs. When the index knows an
// online agent for every ID, only those agents are asked; if any ID is not
// where the index said (or not indexed at all), it falls back to the full
// fan-out, stopping once every ID has been seen. The returned results come
// from live listSessions calls, never from the discovery cache.
func (d *sessionDirectory) locate(ctx context.Context, deadline time.Duration, ids ...string) ([]agentSessionsResult, []agentFanOutError) {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	if agents, ok := d.lookup(ids); ok {
		fo := fanOutListSessions(ctx, d.h, fanOutOptions{deadline: deadline, agents: agents})
		d.record(fo.results)
		if allFound(fo.results, ids) {
			return fo.results, nil
		}
		if ctx.Err() != nil {
			return fo.results, fo.errs
		}
		// Stale entry: the session moved or ended, or the agent failed.
	}

	fo := fanOutListSessions(ctx, d.h, fanOutOptions{deadline: deadline, stopOnIDs: ids})
	d.record(fo.results)
	return fo.results, fo.errs
}

// lookup returns the distinct agents the index holds for ids, or false if
// any ID is unindexed or indexed on a connection that is no longer current.
func (d *sessionDirectory) lookup(ids []string) ([]string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	seen := make(map[string]bool, len(ids))
	var agents []string
	for _, id := range ids {
		e, ok := d.bySession[id]
		if !ok {
			return nil, false
		}
		if !d.current(e.agentName, e.agent) {
			d.dropAgentLocked(e.agentName)
			return nil, false
		}
		if !seen[e.agentName] {
			seen[e.agentName] = true
			agents = append(agents, e.agentName)
		}
	}
	return agents, true
}

// record replaces each answering agent's index entries with the sessions it
// just reported, and drops entries for agents no longer online.
func (d *sessionDirectory) record(results []agentSessionsResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, res := range results {
		d.dropAgentLocked(res.agentName)
		if !d.current(res.agentName, res.agent) {
			continue // disconnected or replaced while answering
		}
		ids := make(map[string]struct{}, len(res.sessions))
		for _, s := range res.sessions {
			if old, ok := d.bySession[s.ID]; ok && old.agentName != res.agentName {
				// The same ID on two agents: keep the newest report.
				delete(d.byAgent[old.agentName], s.ID)
			}
			d.bySession[s.ID] = indexEntry{agentName: res.agentName, agent: res.agent}
			ids[s.ID] = struct{}{}
		}
		d.byAgent[res.agentName] = ids
	}
	for name := range d.byAgent {
		a, ok := d.h.Get(name)
		if !ok || a.Status() != hub.StatusOnline {
			d.dropAgentLocked(name)
		}
	}
}

// dropAgentLocked removes every index entry for the named agent.
func (d *sessionDirectory) dropAgentLocked(name string) {
	for id := range d.byAgent[name] {
		if e, ok := d.bySession[id]; ok && e.agentName == name {
			delete(d.bySession, id)
		}
	}
	delete(d.byAgent, name)
}

// indexLen is the number of indexed sessions (for tests).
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
