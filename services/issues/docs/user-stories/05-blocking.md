# Blocking

## User Stories

- As a user, I can mark ticket A as blocking ticket B so that dependency relationships between work items are explicit
- As a user, I can remove a blocking relationship so that resolved or incorrect dependencies are cleaned up
- As a user, I can view which tickets a ticket blocks so that I understand the downstream impact of a work item
- As a user, I can view which tickets block a ticket so that I know what must be resolved before work can proceed
- As a user, I cannot move a blocked ticket to In-Progress until all blockers are Closed so that work does not start on items with unresolved dependencies
- As a user, I can block a ticket until a point in time (with an optional reason) so that work waiting on an external date (a review, a release window) is not started early; the block lifts on its own when the time passes

## Details

### GraphQL Operations

**Mutations:**
- `addBlockRelation(blockerId: ID!, blockedId: ID!): Ticket` — creates a directional blocking relationship where the blocker ticket blocks the blocked ticket
- `removeBlockRelation(blockerId: ID!, blockedId: ID!): Ticket` — removes the blocking relationship
- `setTicketBlockedUntil(id: ID!, until: String!, reason: String): Ticket!` — time block. The server parses `until`: ISO 8601 with `Z` or an offset (`2026-12-10T15:00:00Z`, `2026-12-10T10:00-05:00`), or `YYYY-MM-DD HH:MM[:SS] <zone>` where zone is an IANA name (`America/New_York`), `UTC`/`GMT`/`Z`, an offset (`+02:00`, `-0500`) or ET/CT/MT/PT (and their S/D forms, stored as the IANA zone). The abbreviations name a region, not a fixed offset: EST/EDT, CST/CDT, MST/MDT and PST/PDT all map to that region's IANA zone, so `10:00 EST` in July means 10:00 New York wall time (14:00 UTC). Rejected: no zone, unknown zone, unparseable, a local time skipped by a DST change, a time not in the future. Ambiguous fall-back times take the earlier instant. `reason` is sanitized (whitespace runs including CR/LF/TAB and U+2028/U+2029 become one space; other C0, DEL and C1 control characters are removed; then trimmed; blank becomes null), max 500 chars after sanitizing, and appears in the auto comment as an inline code span. Replaces any existing time block and adds a comment by the caller.
- `clearTicketBlockedUntil(id: ID!): Ticket!` — removes the time block and adds a comment; a no-op (no comment) when none is set

**Field resolvers:**
- `Ticket.blocks: [Ticket!]!` — tickets that this ticket blocks (downstream dependents)
- `Ticket.blockedBy: [Ticket!]!` — tickets that block this ticket (upstream dependencies)
- `Ticket.blockedUntil: DateTime`, `blockedUntilZone: String`, `blockedUntilReason: String` — the time block (UTC instant; normalized zone such as `America/New_York` for ET, `UTC` for Z/GMT, or `+02:00`; reason). Stays set after it passes until cleared or replaced, so the expiry stays visible
- `Ticket.isTimeBlocked: Boolean!` — `blockedUntil` is set and now < `blockedUntil`, computed at read time
- `Ticket.isBlocked: Boolean!` — time-blocked, or any `blockedBy` ticket not CLOSED

**Query filter:**
- `tickets(isBlocked: Boolean, ...)` — filter tickets by whether they are blocked: an unresolved blocker or an unexpired time block

### CLI Commands

```
issues block add               # --blocker <id> --blocked <id>
issues block remove            # --blocker <id> --blocked <id>
```

### Data Model

- **BlockRelation** — directional join table with `blockerId` (FK to Ticket) and `blockedId` (FK to Ticket). The relationship means "blocker blocks blocked."
- **Ticket.blockedUntil / blockedUntilZone / blockedUntilReason** — nullable columns for the time block

### Integration with FSM

The blocker guard in the state machine checks blocking relationships: a ticket with any `blockedBy` ticket not in CLOSED state cannot transition to IN_PROGRESS. A ticket that is time-blocked (now < `blockedUntil`) cannot transition to IN_PROGRESS either ("Ticket is blocked until <UTC>"); once the time passes it can, with no write needed. This is enforced at the `transitionTicket` mutation level.

### Edge Cases

- A ticket cannot block itself (blockerId must differ from blockedId)
- Adding a duplicate block relation is a no-op or returns the ticket unchanged
- Removing a non-existent block relation returns an error or is a no-op
- Adding a block relation with non-existent ticket IDs returns a not-found error
- Circular blocking (A blocks B, B blocks A) is allowed but both tickets would be unable to move to IN_PROGRESS until the cycle is broken
- When viewing a ticket, both `blocks` and `blockedBy` lists are populated
- Time blocks are supported only by the issues-api provider, not by the GitHub provider

## Acceptance Criteria

- [ ] `addBlockRelation` mutation creates a directional relationship (blocker blocks blocked)
- [ ] `removeBlockRelation` mutation removes the blocking relationship
- [ ] `Ticket.blocks` field resolver returns all tickets blocked by this ticket
- [ ] `Ticket.blockedBy` field resolver returns all tickets blocking this ticket
- [ ] A ticket cannot block itself
- [ ] `tickets(isBlocked: true)` returns only tickets that have unresolved blockers
- [ ] `tickets(isBlocked: false)` returns only tickets with no unresolved blockers
- [ ] A blocked ticket (with any blocker not in CLOSED state) cannot transition to IN_PROGRESS
- [ ] A blocked ticket can transition to IN_PROGRESS after all blockers reach CLOSED state
- [ ] CLI `block add` creates a blocking relationship with --blocker and --blocked flags
- [ ] CLI `block remove` removes a blocking relationship with --blocker and --blocked flags
- [ ] `setTicketBlockedUntil` stores the UTC instant and zone, rejects missing/unknown zones, DST-gap times and past times, and comments
- [ ] `clearTicketBlockedUntil` clears the time block and comments; no-op when none is set
- [ ] A time-blocked ticket cannot transition to IN_PROGRESS until `blockedUntil` passes
- [ ] All blocking operations require authentication

## Related

- **E2E test**: `services/issues-cli/test/e2e/blocking.e2e.ts`
- **Phase**: Phase 3 — FSM + Blocking
