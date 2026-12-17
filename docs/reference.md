**English** | [한국어](reference.ko.md)

# Tool reference

The full list of MCP tools, the `fd` terminal command and the skills, with the habits that go with them.

[← README](../README.md)

---

## Inside a session — 10 MCP tools

There are four to remember: **claim (`pick`) · record (`note`) · close (`finish`) · queue (`land`).**

| Tool | Parameters | When to call |
|---|---|---|
| `board` | `detail` | What work is held right now. Only cards holding a claim |
| `pick` | — | One recommendation + why + **every rejection reason**. Claims nothing |
| `pick` | `item_id` / `item_ids` | Claim + item body + linked judgments + branch/worktree commands |
| `pick` | `leave` | Release your claim. The item returns to `open` and **its id and history survive** |
| `note` | `kind` `body` `item_id` `supersedes` | Record a judgment. 8 kinds: `handoff` `decision` `blocked` `ask` `rejected` `not-done` `verified` `draft` |
| `add` | `id` `title` `body` `paths` `after` `labels` | A queue item. **The id becomes the branch name** |
| `finish` | `item_id` `outcome` `body` `followups` | Judgment + followups + close + release, one call, one transaction |
| `alloc` | `counter_name` | Atomic allocation (logical counters such as a revision number) |
| `land` | `resources` `result` `detail` `leave` | Join the landing queue / check your turn / report and release |
| `label` | `item_id` `add` `rm` | Display-only labels. Only `tickler` is exempt from the starvation axis |
| `amend` | `item_id` `title` `body` `paths` `reason` | Fixes an item's **title, body and paths** in place — those three axes and no others. Only what you pass changes; the old values survive in the revision history |
| `show` | `item_id` | Reads one item — its current body, its revision history and the judgments linked to it, in full. **Closed items too**: this is a read, not a claim. That is the whole point — the only reverse reader of `judgment_link` was `pick`, which only serves `state='open'`, so the 1,985 judgments hanging off closed items were unreachable (5 of them `ask`). Output is capped at 6,000 tokens; past that the oldest judgments come back as titles only **and the response says so** |

Three disciplines hide in that table.

1. **Followups ride in `finish`'s `followups`, not in `add`.** Call `add` beforehand and you can never
   buy back the link to the judgment — it must be in the same call to be attached.
2. **Release a claim with `pick(leave:)`.** Papering over it with `finish(dropped)` changes the id and
   severs the history.
3. **Judgments are never overwritten.** A correction is a new row via `note(supersedes: <judgment id>)`.

## From the terminal — `fd`

```bash
fd status                 # server status banner + board
fd next                   # recommendation only
fd pick <item-id> [<item-id>…]  # claim (with several, the first leads)
fd note --kind decision --body "why it was done this way"
fd finish <item-id> --outcome done --body "① why ② rejected ③ not done ④ only verified"
fd land                   # join the landing queue (--ok|--fail <reason>|--leave <reason> to report/leave)
fd lane wait              # wait for your turn within the turn
fd lane release --row <id> --reason "why it was cut"   # a human reclaims a stuck queue row
fd claim release --item <id> --reason "why it was cut" # a human reclaims a silent session's claim
fd inbox                  # your account's board notifications, inside a session that conversation's share only (fd inbox ack <number> to ack by hand)
fd doctor                 # actually measure this machine's platform axes and the server
```

## The asked-turn gate - refusal codes and the split inbox

While a card has an open asked turn (`status:human`, or `status:human-done` after the human answered) and the asking conversation is
alive (last observation + 15 minutes; a device observation gets 120 more seconds), only the asking conversation handles the card. The
gated writes are a new claim (`pick` - not a resume), `finish` (done · dropped), a `label` write that touches the asked turn (changes the
human state, ends the turn or asks again) and a manual ack that carries a session. What passes: the asking conversation (`--resume`
with the same cc and subagents included), `finish` by the owner of the card's claim (the card's current conversation - with that
account's device token when an account opened the card - or a sibling card with the same ledger cc on the same account and device),
writes without a session (a person's shell, board actions), and a turn with no asking session or past its grace period.

| Code | HTTP | When | What to do |
|---|---|---|---|
| `asker_only` | 409 | Another live conversation asked this card's turn. Nothing is written (`pick` alone leaves one failure metric, `item.claim.fail`). A "not ready yet" code, so it is not kept in the idempotency record | Skip it. Drop a claim you hold with `fd pick --leave` and a landing lane with `fd land --leave` (the refusal releases nothing). The same request goes through after the grace period. A person can end the turn by moving the card on the board |
| `turn_changed` | 409 | `finish`'s `expect_turn` differs from the card's open asked turn, the turn ended, or the card is already closed. The same code when only `expect_turn` was sent without `expect_mark` and that turn was handed off (an old bundle that cannot prove its generation - the card stays open). Checked before the gate. A definite refusal - nothing written, no `current`. The same code also comes from the board's human actions (`/act`), but that is a different route's refusal and carries `current` (board/README "Human actions") | Hand the report to the asking session |
| `bad_expect_turn` | 400 | `expect_turn` is negative | Drop the field or send the first entry id (positive) |
| `bad_session_cc` | 400 | `session_cc` has surrounding spaces, or comes without `session_id` | Send the raw cc of the session row as seen when the request was made, together with `session_id`, or drop the field |
| `bad_query` | 400 | The inbox `for_cc` appears twice, is empty or has surrounding spaces; or `queue` is not the single value `hide`, or comes without `for_cc` | Send one raw value; drop both to read unsplit |
| `not_found` | 404 | The `for_cc` conversation is not in the ledger for this machine (the token's machine) | Check the calling conversation's cc |

- `asker_only` body: `message` (whose share it is, until when that conversation is taken as alive) · `guidance` ·
  `current{op, turn, asker{session, machine, cc} (first 8 characters), last_seen, alive_until}`. MCP gives the same message and guidance.
  A bundle claim is a 409 as a whole when its lead is refused; a later member gets a 200 partial success (that member's
  `reason_code: asker-only`) and the same key replays the first reply even after a restart. The recommendation (`pick` with no item)
  shows the same verdict ahead of time as the rejection reason `asker-only`.
- `POST /api/v1/items/{id}/finish` body `expect_turn` (optional, 0 or more): close only while the card's open asked turn (its first entry
  id) is this one. The worker close hook's replay sends it (`fd finish --expect-turn N` - not sent to a server without the gate marker,
  nothing written). The replay sends this `finish` alone (sending a claim or a label removal first would revive an ended turn). An
  `asker_only` bundle without a turn number is not sent; it is handed off.
- `POST /api/v1/notifications/{id}/ack` body `session_id` (optional): when sent, the ack is that session's, and an unacknowledged answer
  bound to the open turn goes through the gate.
- Conversation proof `session_cc` (optional - in the `pick` (`POST /items/{id}/claim`), `finish`, claim leave (`POST /claims/leave`), label
  and ack bodies, and as a query parameter on the recommendation `GET /items/next`): the cc of the `session_id` session row as seen when the
  request was made. A session row keeps its id across /clear, so the gate and the claim-owner check judge the writer by this value - when it
  differs from the row's current cc the request is a late one from the conversation before /clear: it passes only if that conversation is the
  asker, and never through the claim-holder exception (resume, finish and leave on the same card; finish and leave from a sibling card of the
  same conversation). The sibling branch exists only for requests that carry this value - when both cards' ledger cc match within one account's
  device token (README "A claim belongs to the conversation"). A `pick` of a claim a sibling holds is a 409 `claim_held` ("another card of this
  conversation" - continue there, or `finish` / `fd pick <id> --leave "reason"` from this card), and the recommendation's rejection reason is
  `claimed-by-sibling`. Without it (an old client) the row's current cc is used, except that an open turn a person handed on the board within that same
  session row (from the conversation before /clear to the current one) is a 409 `handed_off` (`current.unproven: true`, guidance "update fd"). `fd` and MCP read the session row fresh from the
  server for every write and send it.
- `GET /api/v1/inbox?project=P&view=notifications&for_cc=<cc>[&queue=hide]`: only the calling conversation's share (the token's machine, cc). Without
  it the inbox is not split. The reply adds the optional field `scope{for_cc (first 8 characters), split, hidden, no_receiver, truncated, unacked,
  hidden_notifications, queued, queued_notifications}`
  and `share` on each returned card (`mine` the asking conversation · `open` not an open asked turn · `no_receiver` no session to receive -
  pick to take it). The share is, per (project, card), the gate's verdict for "if this conversation picked it now", applied alike to the
  returned card, the notifications bound to that card's open turn and that card's human notes. Another live conversation's share is
  hidden and counted in `hidden`. An old notification with no turn binding (no `turn`) also follows its card's share when the card has an
  open asked turn (the same conversation the ring goes to). Notifications outside a turn (`turn` 0) and of an ended turn all show. With
  `queue=hide` (the single value `hide`, only together with `for_cc`) the `no_receiver` share (the queue) is hidden too and counted in
  `queued` (cards) and `queued_notifications` (unacknowledged notifications of that share) - without it those cards show as the group. The share is split first, then the display caps
  apply (20 notifications · 50 returned cards · 30 human notes). Each list that reaches the read cap of 256 sets `truncated`. The
  notifications' unacknowledged count (`notifications.unacked`) stays account-wide; `scope.unacked` and `scope.hidden_notifications` count
  the unacknowledged notifications in the read range that are shown and hidden (the shown share past the display cap is `scope.unacked`
  minus the lines sent). The read writes nothing. `fd inbox` sends the harness session variable's cc as `for_cc` as is (404 if the ledger
  has no session for that conversation), and with only `FD_SESSION` it sends that session's current cc - if `FD_SESSION` cannot be found
  or points at a different conversation than the harness cc, or that session has no conversation, it does not read and exits 1 (with no conversation, the line adds that a person's
  shell can unset `FD_SESSION` and call again to read the whole account unsplit). When it
  sends `for_cc` it also sends `queue=hide` and counts the queue in one line ("Queue (no session to receive) n cards · m unacknowledged - not
  this conversation's share. To take one, look in fd board and pick it"). No clue, no `for_cc`, and a head line "Whole account (unsplit)"
  (on standard error with `--json`).
- `asker_gate: true` in `GET /healthz`: the marker of a server with the gate on. A new CLI sends no turn condition and no automatic replay
  to a server without it.

### Reading the receiving session

These fields read the expected values and candidates for the write that hands a card's open asked turn to another conversation
(`POST /api/v1/handoffs`). All of them only read.

- The receiver field `receiver{state, session, machine, cc, label, turn, mark, handed, last_seen, alive_until, cleared, waiting{count,
  since}}` exists only on cards with an open asked turn. `state` is `none` (the write that opened the turn had no coordinating session) ·
  `quiet` (the asking conversation went quiet) · `alive` · `legacy` (a turn from before asker records). `none` and `quiet` are the queue
  (no session to receive), and another session's `pick` takes that answer. `turn` is the turn's first entry id and `mark` the asking
  session's generation (the value a handoff and `finish`'s `expect_mark` send) - a different field from `view.turn` (the human actions'
  expected value). `cleared` is the cc of the new conversation the asking session row opened with `/clear` (a hint); `waiting` is the count
  and earliest time of the open answers (not acked, not handled) bound to a queued turn. It appears in `receiver` of
  `GET /api/v1/items/{id}`, `open_receivers.<id>` of `GET /api/v1/dashboard.json`, and the cards' `receiver` in the server board's
  `/ui/item.json` and `/ui/board.json`. It sits next to the marks (`view`, `mark`, `open_marks`), not inside them - a mark is the
  expected value of human actions and moves, so a display field that changes on every read stays out of it. If it cannot be read the
  field is absent and `failures` carries a `receiver` line.
- The waiting tally `receiver_waits{cards, count, oldest, clipped}`: `GET /api/v1/dashboard.json` (when the open queue is asked for) and
  `/ui/board.json` carry the same field. It is counted apart from the ledger's delivery waiting (a session can receive, but the doorbell
  does not reach it). It counts only the first 500 cards in id order and sets `clipped` past that. `fd board` prints "answer queue n
  cards (no session to receive) · oldest t" when it is not 0, and "none in the first 500 cards · later cards not counted" when it is 0 with
  `clipped` (a real 0 stays silent).
- `GET /api/v1/receivers?project=P&item=<id>` (the server board's `/ui/receivers.json` - the same handler): `{project, item, at, receiver,
  hold{holder, since, label, machine, cc}, candidates[], same_asker[], truncated}`. The `machine` · `cc` of `hold` are the holding
  session row's current conversation - whether a handoff releases that hold is told by this whole conversation, not by the label (the
  label carries only the first 8 characters of the cc, so two different conversations can share it). A handoff 409's `current.cards[]`
  also carries `holder` · `holder_label` · `holder_machine` · `holder_cc` · `since` for a held card. Candidates are the open conversations in the scope with the asker
  limit lifted (the card's project, its root, the conversations of the card's sessions) that pass the same target check as the handoff
  write; the current asking conversation itself is left out. The receiving accounts are, per candidate, the ones after handing to that
  conversation (a claim held by another conversation is released by the handoff) - the list equals the targets a handoff carrying the
  right `release` accepts. Each candidate has `session, machine, machine_name, cc, label, rung, reachable, last_seen, alive_until, claims[],
  claims_out_of_scope, project, launch_rel, cleared_of_current, recommended`. `reachable` says whether the ledger doorbell would reach it
  after handing to it (the planner's own check for the handed turn - session observations from the receiving account's devices), and
  `rung` is the order slot: the unrestricted ladder rung 1-5 when it sits on one, 6 when it is reachable but on no rung (a conversation
  whose launch place is unknown or that was launched in a subdirectory of the root), 0 when not reachable. Reachable candidates come
  first in rung order, unreachable ones after, latest observation first. `recommended` is the first reachable one (a `/clear`-related
  candidate if it is reachable), and there is none while the asking conversation is alive or nothing is reachable - the candidate cap never
  cuts it. `claims` are the cards that conversation holds that this card's project can read; the rest are only counted in
  `claims_out_of_scope`. `same_asker` lists the other cards whose receiver is the same conversation (with the handoff's expected `turn` · `mark` ·
  hold). Caps: 32 candidates, 50 same-asker cards. A broken, repeated or empty query is 400 `bad_query` · `missing_project` ·
  `missing_item`; an unknown card is 404.
- Recommendation (`pick` with no item): when the lead is a queued card with a bound answer it carries the marker
  `queued_answer{count, since}` ("answer waiting · no session to receive t") - it plays no part in ranking. A queued card this session cannot
  receive (a worker without a coordinating conversation, for example) is rejected as `asker-unfit`. When an account-less conversation
  fails only the receiving-account check, it picks without a handoff record (as before handoffs existed).
- The card result `released` in a handoff reply: the receiver already was that conversation, and only another conversation's claim was
  released (the generation stays). The 409 `asker_unfit` `current.why` is the target reason, `no_coordinator` when no receiving
  conversation could be decided.
- Notification delivery `delivery.reassigned`: an attempt was ended because a handoff moved it to another conversation ("handed off").
- Returned cards in the inbox carry `handed`: in a split inbox, the branch (`board` · `pick`) when that card's turn was set by a handoff.
  The receiving conversation has none of the earlier context - read the card body and judgments first.

## 4 skills — they exist so you do not memorize the order

| Skill | When | What it does |
|---|---|---|
| `/fd-setup` | First time on a machine | Measure state, decide server vs. client, install and start **only what is missing** |
| `/fd-pickup` | Starting a session | Board → recommendation → claim → **read the linked judgments** |
| `/fd-handoff` | Work is done | Judgment + followups + close item + release, in one call |
| `/fd-update` | The board looks stale | Bring server, plugin and DB up to date |

---

## What the plugin attaches

Enabling it attaches all of the following.

| What | When |
|---|---|
| `SessionStart`(startup\|resume\|clear\|compact\|fork) hook | Registers the session and injects the board summary, your claims, unacknowledged notes and a **server status banner** |
| `UserPromptSubmit` hook | `prompt` signal + unacknowledged notices |
| `PostToolUse`(Edit\|Write\|NotebookEdit) hook | `tool` signal + **uncommitted footprints** — the only source for the path-overlap axis |
| `PostToolUse`(AskUserQuestion) hook | Writes the answer a person picked in the question tool to that question's decision card — a pick closes the card |
| `PreToolUse`(Agent) hook | **Blocks** launching a worker whose prompt has no `fd:<id>` (or `fd:none`), and otherwise tags that card `status:running` — one of the two hooks that block. A separate `async` command on the same event reports the worker run start to the board display |
| `PreToolUse`(AskUserQuestion) hook | Opens a decision card for each choice question asked through the question tool — never blocks |
| `PreToolUse`(Edit\|Write\|NotebookEdit) hook | **Blocks** an edit to a file inside the main worktree of a repository bound on this machine, unless git ignores it, and points to the worktree of a `pick`ed item. Allows the edit when it cannot decide; `FD_MAIN_TREE_GUARD=off` turns it off |
| `SubagentStop` hook | Closes the worker's card, or tags it or records a block, from the `FD_FINISH` · `FD_OWNER` · `FD_BLOCKED` lines in the worker's last message. A separate `async` command on the same event reports the worker run end to the board display |
| `PreCompact` hook | Leaves the coordinates as a draft judgment just before compaction |
| `Stop` hook | Asks for prescriptions at end of turn and injects them as `additionalContext` |
| `SessionEnd` hook | Records on this machine's receiver that the conversation left this process (whatever the end reason), and only when the reason is `/clear` closes the leaving conversation's session card (not while it holds a claim) |
| 10 MCP tools | `board` `pick` `note` `add` `finish` `alloc` `land` `label` `amend` `show` |
| 4 skills | `fd-pickup` · `fd-handoff` · `fd-setup` · `fd-update` |

**Every hook is fail-open.** `bin/fd` is a shell launcher; the first hook builds `server/` and caches
it under `~/.cache/flightdeck/bin` **per source tree** — so the location does not vary by channel
(hook, MCP, shell) and different source trees get **different files**. **Without Go it prints guidance
and the session continues unaffected.**
