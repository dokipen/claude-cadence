package session

import "fmt"

// LiveSessions splits the sessions an agentd shutdown would leave behind
// (creating or running state) by what happens to them, as "name (id)" labels.
//
// detached: sessions with a PTY holder (#700). agentd only detaches from
// them; the holder keeps the agent running and the next agentd reconnects.
//
// terminated: sessions without a holder (created before the holder existed,
// or by the in-process fallback). Their PTY master closes with agentd, and
// agents such as Claude Code exit when it does (#698).
func LiveSessions(sessions []*Session) (detached, terminated []string) {
	for _, s := range sessions {
		if s == nil || (s.State != StateRunning && s.State != StateCreating) {
			continue
		}
		label := s.ID
		if s.Name != "" {
			label = fmt.Sprintf("%s (%s)", s.Name, s.ID)
		}
		if s.HolderSocket != "" {
			detached = append(detached, label)
		} else {
			terminated = append(terminated, label)
		}
	}
	return detached, terminated
}
