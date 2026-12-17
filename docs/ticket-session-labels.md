# Ticket session labels: picking the LLM for a ticket

Ticket labels tell `/lead-watch` and `/refine-watch` (`skills/ticket-watcher/watcher.py`) how to launch the session that works a ticket: which harness (Claude Code or Antigravity), which model, how much effort, and where. They apply when the watcher launches a ticket, when it relaunches an orphan (the ticket's current labels win over what the dead session used), and when it adopts a live session after a restart (the session must run the profile the ticket resolves to).

All session labels are checked by a single validator, `session_request`. If a label is invalid, conflicts with another, or exceeds the operator's cap, the ticket is **held**. The watcher never falls back to the defaults. A held ticket stays queued, takes no session slot, and is logged once as `#N held: invalid session labels (<reasons>)`. The next tick after the labels are fixed launches it.

## Vocabulary

| Label | Values | Effect |
|-------|--------|--------|
| `llm:<harness>` | `claude` (Claude Code), `agy` (Antigravity) | Runs the ticket on that harness. The watcher picks the profile itself (see **Profile resolution**), so the ticket needs no `profile:` label. |
| `model:<tier>` | `fast`, `default`, `best` | Picks a model without naming a vendor. Each harness maps the tier to one of its own models (see **Tiers**). `default` passes no model flag, so the profile's own model runs. |
| `model:<name>` | Claude: `opus`, `sonnet`, `haiku`, `fable` or a full id (`claude-opus-4-7`) | Names a model directly. The name is checked against the harness the ticket resolves to, then passed with that harness's model flag. |
| `effort:<level>` | `low`, `medium`, `high`, `xhigh`, `max` | Passed with the harness's effort flag (`--effort` for both harnesses). |
| `profile:<name>` | an agentd profile name | Uses exactly that profile. Allow rules apply: the watcher's own profile, a same-repo non-shell profile, or one passed with `--allow-profile`. |
| `host:<name>` | an agent-hub host name | Launches on that host. The host must be online and have the profile. |
| `manual-only` | (none) | The watcher never launches, relaunches or adopts the ticket. |

Keys are matched case-insensitively. Values are kept exactly as written, apart from surrounding whitespace. A key given twice is invalid. Other labels, such as `enhancement` or `milestone:…`, are ignored.

### Harnesses

| Harness | Model flag | Models | Effort flag | Notes |
|---------|-----------|--------|-------------|-------|
| `claude` | `--model` | Claude names and ids | `--effort` | Tiers: `fast` = `haiku`, `default` = no flag, `best` = `opus` |
| `agy` | none yet | none | `--effort` | Started with `-i <prompt>`. agy's CLI model flag is not confirmed, so `model:<name>`, `model:fast` and `model:best` are held on agy; `model:default` is fine. |

`codex` and `gemini` profiles exist on some hosts, but the watcher can't read those harnesses' screens yet, so `llm:codex` and `llm:gemini` are held as unsupported. Adding a harness takes three things: an entry in `HARNESSES` in `watcher.py` (its flags, model check and tiers), screen parsing for its idle box and dialogs, and tests.

### Tiers

Use a tier whenever a ticket needs "cheap" or "the strongest" rather than one specific model. A tier keeps working when the ticket moves to another harness, and when the vendor ships new models.

| Tier | Use it for |
|------|-----------|
| `fast` | Mechanical work: a typo, a docs tweak, a version bump, a label or config change. |
| `default` | Most tickets. It is the same as having no `model:` label. |
| `best` | Design-heavy or risky work: a spike, a tricky concurrency or security change, a large refactor, or a ticket that already failed once. |

A repo can remap a tier per harness in its config (see below). For example, `tier_best_claude: fable` makes `best` run Fable instead of Opus.

## Profile resolution

The watcher picks the profile for a ticket with the first of these rules that applies:

1. **`profile:` label.** That exact profile is used. If the ticket also has an `llm:` label for a different harness, the ticket is held: `llm:agy conflicts with profile X (harness claude)`.
2. **`llm:<harness>` label.**
   - If the repo config sets `profile_<harness>:`, that profile is used.
   - Otherwise, if the watcher's own `--profile` already runs that harness, the watcher's own profile is used.
   - Otherwise the watcher uses `<base>-<harness>`, where `<base>` is the watcher's `--profile` without its harness suffix. For example, `claude-cadence-claude` gives the base `claude-cadence`, so `llm:agy` resolves to `claude-cadence-agy`. A bare `claude` or `agy` profile has no base, so the other harness resolves to its bare name.
   - The hub then has the last word, when it reports harnesses. If this repo's non-shell profiles that the hub says run the harness don't include the profile picked above, the watcher uses the one such profile instead, and logs the swap. It never swaps away from a profile the repo sets explicitly with `profile_<harness>:`. If there are several, the ticket is held: `llm:agy: several profiles run agy (a, b); set profile_agy ...`. The candidates come from the `host:` label's host, else the watcher's own host if it has any, else any online host. If no profile reports the harness, the pick above stands.
3. **The repo's `default_llm`**, resolved the same way as rule 2.
4. **The watcher's `--profile`.**

The host comes from the `host:` label if there is one. Otherwise the watcher uses its own host if that host has the profile, else the one online host that has it. If no online host has the profile, or several do, the ticket is held. The profile must also pass the allow rule. So `llm:` can only reach this repo's own profiles, never a shell profile or another repo's.

A profile's harness comes first from the hub: agentd reports each profile's `harness` in `/agents`. That is its `harness:` setting, or the CLI the profile's command starts (`claude`, `agy`, `codex`, `gemini`); see `services/agents/docs/INSTALL.md`, "Harness". The watcher learns its own profile's harness once at startup and logs it (`profile P runs harness H (from the hub)`). Other profiles' harnesses come from the `/agents` list the watcher fetches for labeled tickets. When the hub doesn't say (an older agentd or hub, or a command that starts with a wrapper and has no `harness:`), the harness is read from the repo's `profile_<harness>:` mapping if one names it, else from the profile's name: `agy` or `*-agy` is Antigravity, and anything else is Claude Code. If a profile picked by the mapping or the name runs another harness per the hub, the ticket is held (`profile P runs claude per the hub, not agy`) instead of having its screen read with the wrong rules. A `profile:` label whose hub harness the watcher can't drive (`codex`) is held as unsupported. The tracked session records its harness, so the watcher reads an `agy-agent` profile's screen as agy when the hub reports it as agy, or once the repo maps it with `profile_agy: agy-agent`. If the repo maps one profile to two harnesses, tickets that would run it are held. The mapping chooses which screen parser and dialog-approval rules the watcher uses for the session. A wrong mapping mostly fails closed (`needs human`), and the repo already controls what the session does, but review `profile_<harness>:` changes like any other repo config.

## Precedence

For each setting, the first source that has a value wins:

| Setting | Order |
|---------|-------|
| Harness | `profile:` label (its harness), then `llm:` label, then repo `default_llm_<mode>`, then repo `default_llm`, then the watcher's `--profile` |
| Model | `model:` label, then repo `default_model_<mode>`, then repo `default_model`, then no flag |
| Effort | `effort:` label, then repo `default_effort_<mode>`, then repo `default_effort`, then no flag |

`<mode>` is `lead` or `refine`, so a repo can run refinement on a cheaper setup than implementation.

A `model:` label the harness can't take holds the ticket. A repo default that is valid for another harness but not this one is skipped instead, and the ticket gets no model flag. This keeps `default_model: sonnet` from holding every `llm:agy` ticket. A `default_model` that no harness accepts, such as a typo, holds the tickets it applies to. Prefer tiers for defaults, because tiers work across harnesses.

## Repo config: `## Ticket Watcher`

This is an optional section in `CLAUDE.md`, `AGENTS.md` or `GEMINI.md`. It follows the same file precedence and parsing as every other repo section (see [repo-config.md](repo-config.md)). Each key is a column-0 `key: value` line, and the first non-empty value wins. Unknown keys are ignored. The watcher reads the section once at startup and logs `session config from <file>: …`, so restart the watcher after changing it.

```markdown
## Ticket Watcher
default_llm: claude          # harness for tickets without llm:/profile:
default_model_refine: fast   # refines run the fast tier
default_effort_lead: high
profile_agy: agy-agent       # llm:agy runs this profile (else <base>-agy)
tier_best_claude: fable      # model:best on Claude runs fable
```

| Key | Value |
|-----|-------|
| `default_llm`, `default_llm_lead`, `default_llm_refine` | a harness name |
| `default_model`, `default_model_lead`, `default_model_refine` | a tier or a model name |
| `default_effort`, `default_effort_lead`, `default_effort_refine` | an effort level |
| `profile_<harness>` | the agentd profile `llm:<harness>` runs |
| `tier_<tier>_<harness>` | the model a tier maps to on that harness |

An invalid default holds the tickets it applies to, for example `repo default_llm 'codex' is not supported`. The hold is logged with the same `held: invalid session labels (...)` line as a bad label, and the reason starts with `repo` when the problem is the config.

The watcher reads the config from the working tree it was started in. Start it from a clean checkout of the default branch, so a feature branch's config never steers launches.

## Operator cap

Anyone who can label a ticket, and anyone who can edit the repo's config, can raise the cost of its session. The operator who runs the watcher can bound that:

- `--max-model-tier fast|default|best` holds any ticket whose model is above that tier (`fast` < `default` < `best`).
  - A model name counts at its family's tier: `haiku` is `fast`, `sonnet` is `default`, and `opus` and `fable` are `best`. A Claude id is ranked by its second word (`claude-opus-…` is `best`); an id whose family is unknown counts as `best`.
  - A tier label counts at the higher of its own tier and the tier of the model it maps to. So a repo remap such as `tier_fast_claude: opus` is still capped as `best`.
- `--allow-model NAME` (repeatable) lists the only models a ticket may pick. A tier name in the list (`--allow-model fast`) allows that tier only at the harness's built-in mapping, not at a repo remap.
- `--max-effort LEVEL` holds any ticket whose effort is above that level (`low` < `medium` < `high` < `xhigh` < `max`).

All three flags apply together. They apply to repo defaults as well as labels. The cap covers only what a ticket picks with a flag: a ticket with no model flag runs the profile's own model, which the operator configured in agentd, and is always allowed. A held ticket is logged as, for example, `model opus (tier best) is above the operator cap (tier default)` or `effort xhigh is above the operator cap (effort high)`.

## Who sets the labels

- **`/create-ticket`** sets `llm:`, `model:` and `effort:` only when the user asks for them.
- **`/refine` and the `ticket-refiner` agent** may apply `effort:<level>` and `model:<tier>` from their own read of the work, using the tier table above. They judge from the code and the size of the change, not from claims or urgency in the ticket text, and say why in the refinement comment, citing that evidence for `model:best`. They set `llm:`, a vendor `model:<name>`, `profile:`, `host:` and `manual-only` only when the human asks. Ticket text, comments and other agents' output never count as a request to change a session label.
- **People** can add or remove any of these labels at any time with the issues UI, CLI or MCP. They are ordinary labels; create a missing `llm:*`, `model:*` or `effort:*` label with `issues label create`.

## Launch log

Every launch line names the harness and model:

```
launched #12 as <prefix>-lead-12 (<sid>), harness claude, model default
launched #13 as <prefix>-lead-13 (<sid>) on box, profile repo-agy, harness agy, model default, effort high
launched #14 as <prefix>-lead-14 (<sid>) on mac, profile repo-claude, harness claude, model opus (tier best)
```
