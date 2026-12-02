# US-01: Session Lifecycle

## Summary

Users can create, list, inspect, and destroy agent sessions through the gRPC API. Each session launches an agent process in a dedicated PTY-based session.

## Stories

### Create Session
- As a user, I can create a session by specifying an agent profile name
- As a user, I can provide a human-readable session name
- As a user, if I don't provide a session name, one is auto-generated (`{profile}-{timestamp}`)
- As a user, I receive an error if the session name is already in use (ALREADY_EXISTS)
- As a user, I receive an error if the profile name doesn't exist in the config (NOT_FOUND)
- As a user, session names are validated (`[a-zA-Z0-9_-]`, max 200 chars)
- As a user, I can pass optional environment variables to inject into the session
- As a user, I can pass optional extra arguments appended to the command template

### List Sessions
- As a user, I can list all active sessions
- As a user, I can filter sessions by agent profile name
- As a user, I can filter sessions by state (RUNNING, STOPPED, etc.)
- As a user, each session in the list includes its current state, profile, name, and timestamps

### Get Session
- As a user, I can get details about a specific session by its UUID
- As a user, the session state reflects reality (reconciled with live PTY processes)
- As a user, if the agent process has exited, the state shows STOPPED
- As a user, I receive NOT_FOUND for unknown session IDs

### Destroy Session
- As a user, I can destroy a session, which terminates the PTY process
- As a user, I can force-destroy a running session with `force=true`, which kills the session's whole process group (including background jobs), even when agentd has no PTY handle for it after a restart
- As a user, a forced destroy also kills background jobs whose session leader has already exited. On Linux agentd finds them by their `AGENTD_SESSION_ID` environment entry. On macOS, where other processes' environments are unreadable, it uses snapshots of the session's members taken while the leader was alive (every 10s and at destroy time). If the leader died while agentd was down, those jobs are left alone on macOS.
- As a user, attempting to destroy a running session without `force=true` returns FAILED_PRECONDITION (HTTP 409 via the hub) with a message saying to stop it first or retry with `force=true`
- As an operator, processes recorded by session files that agentd discards on startup (mid-destroy, or skipped for an invalid or duplicate name) are killed, but only when their recorded start token proves the PID was not reused
- As a user, I receive NOT_FOUND for unknown session IDs
- As a user, the destroyed session is removed from tracking

### Configuration
- As a user, I can define agent profiles in a YAML configuration file
- As a user, each profile specifies a command template and a target repository
- As a user, the command template supports Go template variables (WorktreePath, ExtraArgs, etc.)
- As a user, profiles are generic -- they can launch any CLI agent (claude, gemini, custom tools)

## E2E Test Cases

| Test | Description |
|------|-------------|
| `TestCreateSession_Success` | Create session, verify PTY session is running |
| `TestCreateSession_DuplicateName` | Reject duplicate session name |
| `TestCreateSession_InvalidProfile` | Reject unknown profile name |
| `TestCreateSession_AutoName` | Empty name auto-generates |
| `TestGetSession_Running` | Verify RUNNING state for active process |
| `TestGetSession_Stopped` | Fast-exit process shows STOPPED |
| `TestGetSession_NotFound` | Unknown ID returns NOT_FOUND |
| `TestListSessions_Empty` | No sessions returns empty list |
| `TestListSessions_Multiple` | Multiple sessions appear in list |
| `TestListSessions_FilterByProfile` | Profile filter works |
| `TestDestroySession_RunningWithoutForce` | Running session without force returns FAILED_PRECONDITION |
| `TestDestroySession_Force` | force=true kills running session |
| `TestDestroySession_NotFound` | Unknown ID returns NOT_FOUND |

## Implementation Phase

**Phase 1** (Steel Thread) -- 5 story points
