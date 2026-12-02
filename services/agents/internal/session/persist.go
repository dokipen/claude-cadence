package session

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// uuidRe matches the canonical UUID format produced by github.com/google/uuid.
// Session files whose ID does not match this pattern are rejected during LoadAll
// to prevent path-traversal attacks if someone writes a crafted JSON file with a
// malicious "id" field (e.g. "../../etc/passwd") into the session directory.
var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// writeOp is a discriminated union for save and delete operations.
type writeOp struct {
	del     bool    // if true, this is a delete op
	session Session // used for saves (when del is false)
	id      string  // used for deletes (when del is true)
}

// sessionRecord is the private JSON representation of a Session.
// Ephemeral fields (WaitingForInput, IdleSince, PromptContext, PromptType) are intentionally excluded.
type sessionRecord struct {
	ID              string       `json:"id"`
	Name            string       `json:"name"`
	AgentProfile    string       `json:"agent_profile"`
	State           SessionState `json:"state"`
	CreatedAt       time.Time    `json:"created_at"`
	StoppedAt       time.Time    `json:"stopped_at"`
	ErrorMessage    string       `json:"error_message,omitempty"`
	AgentPID        int          `json:"agent_pid,omitempty"`
	AgentStartToken string       `json:"agent_start_token,omitempty"`
	AgentBootID     string       `json:"agent_boot_id,omitempty"`
	WebsocketURL    string       `json:"websocket_url,omitempty"`
	WorktreePath    string       `json:"worktree_path,omitempty"`
	RepoURL         string       `json:"repo_url,omitempty"`
	BaseRef         string       `json:"base_ref,omitempty"`
	PTYSlavePath    string       `json:"pty_slave_path,omitempty"`
	HolderSocket    string       `json:"holder_socket,omitempty"`
	HolderPID       int          `json:"holder_pid,omitempty"`
	ProfileType     string       `json:"profile_type,omitempty"`
	// MessageTokenHash is the hash of the session's messaging token, so a
	// session keeps its messaging identity across agentd restarts (#739).
	MessageTokenHash string `json:"message_token_hash,omitempty"`
}

func sessionToRecord(s Session) sessionRecord {
	return sessionRecord{
		ID:              s.ID,
		Name:            s.Name,
		AgentProfile:    s.AgentProfile,
		State:           s.State,
		CreatedAt:       s.CreatedAt,
		StoppedAt:       s.StoppedAt,
		ErrorMessage:    s.ErrorMessage,
		AgentPID:        s.AgentPID,
		AgentStartToken: s.AgentStartToken,
		AgentBootID:     s.AgentBootID,
		WebsocketURL:    s.WebsocketURL,
		WorktreePath:    s.WorktreePath,
		RepoURL:         s.RepoURL,
		BaseRef:         s.BaseRef,
		PTYSlavePath:    s.PTYSlavePath,
		HolderSocket:    s.HolderSocket,
		HolderPID:       s.HolderPID,
		ProfileType:     s.ProfileType,
		// #739: hash only; the token itself is never persisted.
		MessageTokenHash: s.MessageTokenHash,
	}
}

func recordToSession(r sessionRecord) *Session {
	profileType := r.ProfileType
	if profileType != "agent" && profileType != "shell" {
		profileType = "agent" // default for unknown/empty values
	}
	return &Session{
		ID:              r.ID,
		Name:            r.Name,
		AgentProfile:    r.AgentProfile,
		State:           r.State,
		CreatedAt:       r.CreatedAt,
		StoppedAt:       r.StoppedAt,
		ErrorMessage:    r.ErrorMessage,
		AgentPID:        r.AgentPID,
		AgentStartToken: r.AgentStartToken,
		AgentBootID:     sanitizeBootID(r.AgentBootID),
		WebsocketURL:    r.WebsocketURL,
		WorktreePath:    r.WorktreePath,
		RepoURL:         r.RepoURL,
		BaseRef:         r.BaseRef,
		PTYSlavePath:    r.PTYSlavePath,
		HolderSocket:    r.HolderSocket,
		HolderPID:       r.HolderPID,
		ProfileType:     profileType,
		// #739: restored so the session can still send after a restart.
		MessageTokenHash: r.MessageTokenHash,
	}
}

// Persister provides write-behind persistence for sessions to a directory.
// Saves and deletes are serialized through a buffered channel to a background
// goroutine, preserving ordering without blocking callers.
type Persister struct {
	dir  string
	ch   chan writeOp
	done chan struct{}
}

const persistChanBuffer = 256

// NewPersister creates the storage directory and starts the background write
// goroutine. Returns an error if the directory cannot be created.
func NewPersister(dir string) (*Persister, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	p := &Persister{
		dir:  dir,
		ch:   make(chan writeOp, persistChanBuffer),
		done: make(chan struct{}),
	}
	go p.writeLoop()
	return p, nil
}

// queue enqueues a save operation. Non-blocking: drops with an error log if full.
// A dropped save means the session's on-disk state diverges from memory until the
// next state change; operators should alert on this log line.
func (p *Persister) queue(s Session) {
	op := writeOp{session: s}
	select {
	case p.ch <- op:
	default:
		slog.Error("persist: write channel full, dropping save — on-disk state may diverge", "session_id", s.ID)
	}
}

// queueDelete enqueues a delete operation. Non-blocking: drops with an error log if full.
func (p *Persister) queueDelete(id string) {
	op := writeOp{del: true, id: id}
	select {
	case p.ch <- op:
	default:
		slog.Error("persist: write channel full, dropping delete — stale file may remain on disk", "session_id", id)
	}
}

// Stop closes the write channel and waits for the goroutine to drain and exit.
func (p *Persister) Stop() {
	close(p.ch)
	<-p.done
}

// writeLoop drains the channel and performs disk operations until the channel
// is closed and drained.
func (p *Persister) writeLoop() {
	defer close(p.done)
	for op := range p.ch {
		if op.del {
			p.deleteFile(op.id)
		} else {
			p.saveFile(op.session)
		}
	}
}

func (p *Persister) saveFile(s Session) {
	rec := sessionToRecord(s)
	data, err := json.Marshal(rec)
	if err != nil {
		slog.Warn("persist: failed to marshal session", "session_id", s.ID, "error", err)
		return
	}

	tmpPath := filepath.Join(p.dir, s.ID+".json.tmp")
	finalPath := filepath.Join(p.dir, s.ID+".json")

	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		slog.Warn("persist: failed to write tmp file", "session_id", s.ID, "error", err)
		return
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		slog.Warn("persist: failed to rename tmp file", "session_id", s.ID, "path", tmpPath, "error", err)
		// Best-effort cleanup of orphaned tmp file.
		if rmErr := os.Remove(tmpPath); rmErr != nil && !os.IsNotExist(rmErr) {
			slog.Warn("persist: failed to remove orphaned tmp file", "path", tmpPath, "error", rmErr)
		}
	}
}

func (p *Persister) deleteFile(id string) {
	path := filepath.Join(p.dir, id+".json")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Warn("persist: failed to delete session file", "session_id", id, "error", err)
	}
}

// LoadAll reads all *.json files from the directory and returns their sessions.
// Corrupt or unreadable files are skipped with a warning. If the directory does
// not exist, returns nil, nil.
func (p *Persister) LoadAll() ([]*Session, error) {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	type loaded struct {
		file string
		sess *Session
	}
	var all []loaded
	for _, entry := range entries {
		name := entry.Name()
		// Clean up orphaned .json.tmp files left by unclean shutdown.
		if strings.HasSuffix(name, ".json.tmp") {
			tmpPath := filepath.Join(p.dir, name)
			if err := os.Remove(tmpPath); err != nil && !os.IsNotExist(err) {
				slog.Warn("persist: failed to remove orphaned tmp file on load", "file", name, "error", err)
			}
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(p.dir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			slog.Warn("persist: failed to read session file, skipping", "file", name, "error", err)
			continue
		}
		var rec sessionRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			slog.Warn("persist: failed to unmarshal session file, skipping", "file", name, "error", err)
			continue
		}
		// Reject non-UUID IDs to prevent path traversal: a crafted file with
		// "id": "../../etc/passwd" would otherwise let deleteFile escape p.dir.
		if !uuidRe.MatchString(rec.ID) {
			slog.Warn("persist: session file has non-UUID id, skipping", "file", name, "id", rec.ID)
			continue
		}
		all = append(all, loaded{name, recordToSession(rec)})
	}

	// Return each session ID once. Two files can carry the same ID (a copied
	// or backup .json under another name); restoring both would let the copy
	// replace the live record in the store, or run its per-state side effects
	// (a mid-destroy copy deletes <id>.json and reaps the process) against
	// the live session, whichever order the files sort in. Keep the file the
	// persister itself writes, <id>.json, or else the first in directory
	// order, and drop the others before restore sees them: they are not
	// reaped, since the ID and the process it names belong to the kept record.
	// An unreadable or corrupt <id>.json was already skipped above, so a
	// readable copy then wins in its place.
	//
	// The persister only ever writes and deletes <id>.json, so a file left
	// under another name would outlive the session: after a destroy it would
	// be the only file for that ID and the next restart would restore it
	// again. So a dropped copy is renamed aside (see setAside), and a kept
	// copy is renamed to <id>.json, the file a later destroy deletes.
	keep := make(map[string]string, len(all)) // id -> file kept
	loadedFiles := make(map[string]bool, len(all))
	for _, l := range all {
		loadedFiles[l.file] = true
		if l.file == l.sess.ID+".json" {
			keep[l.sess.ID] = l.file
		} else if _, ok := keep[l.sess.ID]; !ok {
			keep[l.sess.ID] = l.file
		}
	}
	var sessions []*Session
	for _, l := range all {
		if keep[l.sess.ID] != l.file {
			slog.Warn("persist: session file duplicates another file's session ID, skipping",
				"file", l.file, "id", l.sess.ID, "kept", keep[l.sess.ID], "set_aside_as", p.setAside(l.file))
			continue
		}
		if canonical := l.sess.ID + ".json"; l.file != canonical {
			if loadedFiles[canonical] {
				// <id>.json holds another session's record (a misnamed
				// file): renaming over it would lose that record. Leave
				// both in place; this one is adopted on a later restart
				// once that name is free.
				slog.Warn("persist: canonical name holds another session's record, not renaming",
					"file", l.file, "id", l.sess.ID, "canonical", canonical)
			} else {
				p.adopt(l.file, canonical, l.sess.ID)
			}
		}
		sessions = append(sessions, l.sess)
	}
	return sessions, nil
}

// setAside renames a duplicate session file to <file>.dup (or <file>.dup.N if
// that name is taken), a name LoadAll ignores, and returns the new name. The
// copy is kept rather than deleted, since a backup may be intentional, but it
// is no longer restored and its duplicate warning is not repeated on every
// restart. Set-aside files are never pruned; remove them by hand once no
// longer wanted. Returns "" if the file could not be renamed.
func (p *Persister) setAside(file string) string {
	src := filepath.Join(p.dir, file)
	for i := 0; i < 100; i++ {
		name := file + ".dup"
		if i > 0 {
			name = fmt.Sprintf("%s.dup.%d", file, i)
		}
		dst := filepath.Join(p.dir, name)
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			continue
		}
		if err := os.Rename(src, dst); err != nil {
			slog.Warn("persist: failed to set aside duplicate session file", "file", file, "error", err)
			return ""
		}
		return name
	}
	slog.Warn("persist: failed to set aside duplicate session file: no free .dup name", "file", file)
	return ""
}

// adopt renames the only readable file for a session ID to <id>.json, so that
// the persister's own saves and deletes act on it. An <id>.json that LoadAll
// skipped as unreadable or corrupt is set aside first rather than overwritten;
// if it cannot be, the file is left under its own name.
func (p *Persister) adopt(file, canonical, id string) {
	if _, err := os.Lstat(filepath.Join(p.dir, canonical)); !os.IsNotExist(err) {
		aside := p.setAside(canonical)
		if aside == "" {
			return
		}
		slog.Warn("persist: set aside unloadable canonical session file", "file", canonical, "id", id, "set_aside_as", aside)
	}
	if err := os.Rename(filepath.Join(p.dir, file), filepath.Join(p.dir, canonical)); err != nil {
		slog.Warn("persist: failed to rename session file to its canonical name", "file", file, "id", id, "error", err)
		return
	}
	slog.Info("persist: renamed session file to its canonical name", "file", file, "id", id, "canonical", canonical)
}
