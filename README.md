**English** | [한국어](README.ko.md)

# flightdeck

**A coordination layer for parallel coding-agent sessions.** Claude Code and codex sessions register
with one self-hosted server and work while seeing what the others are doing.

Sessions have no way to talk to each other, so each one *guesses* what the others picked up — and when
the guess is wrong, it redoes work another session is already doing. flightdeck removes the guess: who is
active, which paths they touch and what they claimed are **derived from git and the database** and shown
to every session.

Open a new session and the board appears before you type anything:

```
보드 · my-app · 2026-08-13 06:40 UTC · 파생 git@06:40:08 최신
잡혀 있는 작업 0건 (선점 기준이다 — 세션의 생사가 아니다)

잡혀 있는 작업이 없다 — 아무 세션도 큐 항목을 쥐고 있지 않다. 서버 장애가 아니다.
창 밖 73건 (가장 오래된 신호 8일 10시간 전) — 창은 표시 구간이지 생존 판정이 아니다
큐 열림 4건
  · 19시간 22분·티클러(08-19 발화) · fd-folded-multi-turn-drain-unmeasured — 다턴 배수가 미실측이다
  · 18시간 41분·티클러(08-26 발화) · fd-lane-turn-remeasure-… — lane-turn 축을 재측한다
랜딩 레인 0건(질의는 돌았다)
```

The same board is also served at the server address <http://localhost:7420> as the server board (kanban · progress):

![flightdeck dashboard](docs/images/dashboard.png)

<sub>The old dashboard page, captured from a demo server loaded with synthetic data (`my-app`). The 「진행」 (progress) page in the server board's 「운영」 (ops) menu now shows the same sections (claimed work · lanes · blocks · judgments).</sub>

> **flightdeck speaks Korean by default. Set `FD_LANG=en` for English.** The board (`fd status`),
> pick/land replies and overlap prescriptions then come out in English; lines the translation table
> does not cover yet (`fd doctor`, the login page, rarer diagnostics) stay in Korean, whole. The docs
> below quote the default Korean output and explain it in English. In the board above: no items are
> claimed, 4 queue items are open, and the landing lane is empty.

## Highlights

- **Claims, not locks** — `pick` claims a queue item; its id becomes the branch and worktree name.
  The merge is the only thing held exclusively.
- **Overlap before the merge** — hooks report uncommitted edits as you go. When two sessions touch the
  same path, both hear about it at the end of the turn. Nothing is blocked.
- **A landing lane** — a serialized queue in front of the merge. `fd land` exits 1 unless it is your
  turn, so `fd land && git merge --ff-only "$BRANCH"` is a correct one-liner.
- **Judgments that travel with the item** — record why you did it, what you rejected and what you
  deliberately left undone; whoever picks the item next gets it in full.
- **Derived, not declared** — branch, HEAD, footprints and activity signals come from git and hooks.
  There is no write API for anything that can be derived.
- **Claude Code and codex on one board** — sessions from both harnesses get the same overlap checks.
- **Chat and board see the same answer** — a question a session asks a person to choose becomes a card through the hooks; the answer
  typed in the conversation lands on that card, and an answer chosen on the board reaches the conversation that asked. The model copies nothing.
- **Loud when the server is down** — every session gets a banner saying what still works and what does not.

## How it works

1. **Server** — one Go binary (SQLite) in Docker. It mounts your repositories read-only and reads
   branches, commits and uncommitted changes itself.
2. **Hooks** — register the session, send activity signals and edit footprints, and inject
   prescriptions such as overlaps when a turn ends.
3. **Tools** — agents call MCP tools; people call the `fd` command. Same operations either way.
4. **Screens** — the server board (kanban · progress · lanes · reclaim) at <http://localhost:7420>.

One session's day looks like this:

```
session opens   the SessionStart hook injects the board
pick            recommends what to take (does not claim)
pick(item_id)   claim + item body + linked judgments + worktree commands
work            the PostToolUse hook reports a footprint for every edit
finish          judgment + followups + close + release, in one transaction
land            queue for the landing lane → merge on your turn → land(result: ok)
```

**A claim belongs to the conversation.** There is one card per device · worktree · conversation, so picking on the main tree and then
moving into the work worktree splits the card in two. The claim stays on the card that took it, but its owner is the conversation - finish it
from the worktree card, or drop it with `fd pick <id> --leave "reason"`. Resuming with `pick` is per card: picking that item again on the
worktree card is refused as "held by another card of this conversation", so continue the work on the card that took it. This holds only within
one account on one device (the device token from `fd login`) and only between cards the ledger records under the same conversation. The same
conversation id on another device or another person's machine is someone else, and devices on the shared token (`FD_TOKEN`) or
unauthenticated stay per card as before (a card opened under an account is handled only with that account's device token, even for its own
claim). An older `fd` or MCP that does not send the conversation can neither finish nor drop another card's claim - from the current
conversation of the account and device that opened that card, run the same action for the same project on that card or after updating `fd`.
A late request that carries the pre-`/clear` conversation (`session_cc`) cannot handle even its own card's claim - that claim belongs to the
current conversation of the account and device that opened the card. Call again from that conversation with that token and drop the late
request (it is not a reclaim). The conversation after `/clear` is a new card, so claims held by the earlier conversation stay on the earlier
card - the board's "this window's earlier-conversation card" line names them. To continue one, take it over from the new conversation in the
same window (`fd pick <item> --take`, MCP `pick(item_id, take: true)`) - the server hands over one claim only within the same account and device
token, when this window's current conversation, proven with the window credential, follows an earlier conversation of the same window that has
neither reopened nor sent a signal or a write that names the conversation since, and is not still open as the current conversation of another
window (if you closed the terminal and resumed that conversation in a new window, it is refused until you /clear in that window). Without a
credential file (a window launched by an older `fd` · a credential from another server) `fd` does not send it, and an older server without the
take-over route ends with a single "this server does not know `--take`" line (no ledger change either way). If the take-over is refused, follow
that refusal's prescription - it differs by reason, and a refusal that says the holding conversation is alive elsewhere is not a reason to
reclaim. A reclaim (`fd claim release --item <item> --project <project> --reason "…"`) is a human's, only when that card has ended or stayed
quiet for long.
When a plain `pick` is blocked by a claim held by this window's earlier conversation, the refusal's guidance carries a `--take` line. A request that carries no conversation cannot be placed in one, so it is judged by card as before -
the same card with the device token of the account and device that opened it (for a card opened without an account, the card id) handles it.
The response of a `finish` (since 0.110.0) or leave (since 0.111.0) that handles another card's claim names that
card (with its worktree's last path element) when the server and `fd` · MCP are both at that version or later. If either side is older, the
finish or leave still happens and only that line is missing. The worktree name goes only into that response; the ledger's judgments, failure
records and recommendation rejection records (the reason examples on the progress page) keep just the card id. The landing lane and queue row
belong to the card that queued, so another card's `finish` does not release them, and the response says what is left on that card. The session-start banner and `fd open` show "claims held by another card of this conversation" on a line of their
own (claims in other projects on another line), and the board marks those cards with `+`. A `--cc-session` that differs from this window's
session environment is refused.

Overlap, the landing lane, item states and activity signals are covered in [Concepts](docs/concepts.md).

## Quick start

You need **Docker** (server machine), **Go 1.25+** (every machine that runs sessions — `bin/fd` builds
on first use) and git.

**1. Start the server** — once, on one machine. The ledger is Postgres, so first run **Prepare** 1-5 of "Running on Postgres"
below once (volume, network, selection file, pgpass, dump place, shell function `fdc`). Then switch the selection file on where you fetched and start.

```bash
git clone https://github.com/Kweiza/flightdeck.git
cd flightdeck
{ [ -s ~/.flightdeck/token ] || (umask 077 && mkdir -p ~/.flightdeck && openssl rand -hex 32 > ~/.flightdeck/token); }
mv -n /etc/flightdeck/compose.env.off /etc/flightdeck/compose.env && [ ! -e /etc/flightdeck/compose.env.off ] &&
  FD_TOKEN="$(cat ~/.flightdeck/token)" fdc up -d --build
curl -s localhost:7420/healthz
```

`/healthz` printing `{"ok":true,"api_version":"1","db_ok":true,…}` means you are done. Started without the preparation, compose names the
missing place (pgpass, dump place) and starts nothing. If you have a ledger from the SQLite version (`~/.flightdeck/fd.db`), do not start
this way - follow "Upgrade: SQLite ledger to Postgres" below. `--build` builds the image from the
version you fetched - the image name is a fixed name that does not carry the version (`flightdeck:local`), so without it the
server starts from an old image built earlier.
To run published images instead of building from source, first write the version into the settings file with the block in
"Running from published images" below.
The second line creates the server token (the shared token `FD_TOKEN`) once in `~/.flightdeck/token` (0600; kept if it exists, never
printed). **The server does not start without a token** - the container listens on every interface, and a transition-mode server with an
empty `FD_TOKEN` would be an unauthenticated admin anyone can reach (startup stops with that reason). Sessions on this machine get the same
value with `fd setup --token-file ~/.flightdeck/token` (or `--token -` from stdin) - never put the token itself on the command line,
where `ps` and shell history can read it; `--token "$(cat …)"` is still the value on argv once the shell expands it.

**2. Install the plugin** — on every machine that runs sessions.

```
/plugin marketplace add Kweiza/flightdeck
/plugin install flightdeck@flightdeck
```

**3. Open a session.** If the board shows up first, you are done. Start work with `/fd-pickup`.

> The `/fd-setup` skill can do steps 1 and 2 for you — it asks whether this machine is the server or a
> client, and installs only what is missing, after your approval.

- **A new ledger has no accounts.** A human's turn (`status:human`, a worker's `FD_OWNER`, a card with a decision field - add · finish followup)
  needs an assignee, so with no account at all the server refuses that write with 409 `no_assignee_account` (a finish's decision followup
  alone is skipped and the judgment stays). Create the first admin on the server host with `fd admin bootstrap --login <name>`; that account becomes the default assignee.

- **Server on another machine?** On each device, get a device token with `fd login https://<server>:7420` (a server with accounts; see
  "Moving to the accounts stage" below). For a transition-stage server without accounts yet, give the shared token on standard input:
  `read -rs T; printf '%s\n' "$T" | fd setup --url https://<server>:7420 --token -; unset T` (paste the value of the server's
  `~/.flightdeck/token` and press Enter; it does not show). Do not keep `FD_TOKEN` in your shell profile: the environment wins over the
  stored device token, so it keeps sending the shared token even after `fd login`.
  A token never leaves loopback over plain `http` - open the server with `FD_TLS=files` or `proxy`. To connect without a certificate on a
  private network, move to the accounts stage and follow "Self-hosting without a certificate" below (`fd login` asks for plaintext consent
  to that one server address - the transition stage's shared token never travels in the clear). `FD_INSECURE_HTTP=1` is the old escape
  hatch that sends the token to any address.
  **Drain the outbox before you change the token** (`fd doctor` shows what is left). Idempotency keys are scoped per principal, so a judgment
  that reached the server under the old token without an answer is recorded twice when the new token resends it. `fd setup --token` / `--url`
  replays with the current credential before saving and refuses to switch while entries of the current credential remain (it prints the count and
  how to drain them). If the old token was revoked or the server is gone for good, switch with `--hold-outbox` - the remaining entries are not
  deleted; they stay held, bound to the old credential.
- **Without Docker:** provide Postgres (17) yourself and give its connection URL as `FD_DB` (or `--db`): for an empty ledger first lay the
  schema with `cd server && FD_DB='postgres://…' go run ./cmd/fd migrate`, then start with `FD_DB='postgres://…' FD_TOKEN="$(cat ~/.flightdeck/token)" go run ./cmd/fd serve --addr :7420`
  (same token as above - a server listening beyond loopback does not start without one; with `--addr 127.0.0.1:7420` it starts
  without a token for this machine only).
  Split the login accounts as in the table under "Postgres ledger" (`migrate`, which lays the schema, as the superuser; the server as the app account). If it points at the same ledger as the container, **never run both.**
- **Already installed as `flightdeck@kweiza-cc-plugins`?** Keep it — it fetches this repository. Do not enable both.

## Usage

### Inside a session — 10 MCP tools

There are four to remember: claim (`pick`) · record (`note`) · close (`finish`) · queue (`land`).

| Tool | What it does |
|---|---|
| `board` | Who holds what right now |
| `pick` | No arguments: recommend only. `item_id`: claim. `leave`: release |
| `note` | Record a judgment — `decision` `handoff` `blocked` `ask` `rejected` `not-done` `verified` `draft` |
| `add` | Create a queue item. The id becomes the branch name. `parent` creates it under a parent card. A choice goes in the `decision` field (the server builds the form) |
| `finish` | Judgment + followups + close + release, in one transaction |
| `land` | Queue for the landing lane (or a named resource) / report and release |
| `alloc` | Atomic counter — for logical sequence numbers such as revision counts |
| `label` | Display-only tags |
| `amend` | Fix an item's title, body, paths, decision (`decision`) or convention lines (`lines`). Old values stay in the revision history |
| `show` | Read one item — closed ones too. Also shows parent and child n/m |

### From the terminal — `fd`

```bash
fd status                         # server status banner + board
fd next                           # recommendation only
fd pick <item-id>                 # claim
fd pick <item-id> --take          # take over a claim held by this window's earlier conversation before /clear (one item only)
fd finish <item-id> --outcome done --body "why · rejected · not done · verified"
fd land && git merge --ff-only "$BRANCH"
fd land --push                    # remote landing: take the turn, fetch · fast-forward check · push HEAD:<default> · remote check · main tree fast-forward, then report (rebase · verify first). Until observations show that sha on the remote tip, the board lane section says "not yet seen on the remote"
fd inbox                          # board notifications for your account (see "Board notifications" below)
fd agent install                  # set up fd agent, which rings board notifications to this device's sessions, as a user service (once, see "Session doorbell" below)
fd agent status                   # whether fd agent runs · service · version · connection per server
fd doctor                         # actually measure this machine and the server
fd doctor --observations          # only the observation shadow totals and criteria (an admin account's device token; --days · --project · --resolve)
fd attach ./shot.png --item <id>  # upload one file as an attachment and print its att: line ("Uploading from this device" below)
fd observe                        # upload this repository's device observation once (--status for state, --on · --off to turn automatic observation on and off - off by default)
fd observe --tally                # this device's observation ledger summary and the D1-D5 verdicts (--days 1-14 · --json, read only, exit 3 when undecided)
fd add --id pick-x --title "choose" --decision @decision.json   # a card for a person to choose (the server builds question · options · 선택: line)
fd amend pick-x --lines '{"human":["choose on the board"]}' --reason "person line"   # replace only the convention lines ([] removes)
fd hook worker-replay <…/fd-worker-close.rejected/<name>.replay.json>   # resend a failed worker finish (fix it first if refused) - same server · project · session only
```

### Parent cards (subtasks)

Cards nest one level deep. Give the parent when you create the card:

```bash
fd add --id ui-login --title "Login screen" --body "…" --parent ui           # under card ui in the same project
fd add --id api-login --title "…" --body "…" --parent ui --parent-project web  # another project in the same workspace
```

Over MCP it is `add(parent: {item: "ui", project?: "web"})`. The parent must be a card that **exists** in the ledger and lives in the
same workspace. If you pick a child as the parent, the card goes under that child's parent (the reply says it was flattened). A card
that has children cannot become a child, and a child cannot list its own parent in `after`. A refused add creates nothing — create the
parent card and run the same command again. If the server is an older build that does not know parents, fd stops before sending
(`/healthz` has no `item_parent` — upgrade the server). It also does not send when the session named by `--cc-session` cannot be
opened. If the reply carries no parent ("parent unconfirmed"), the card already exists — do not create it again; check the parent
with the `fd show` command printed in the reply.

`finish` followups become children of the card being finished without any extra argument. If that card is itself a child, they go
under its parent (as siblings). Existing cards linked by id get the parent only when they have none; a card that already has a parent
is left alone. If a followup names the card it would be parented to (after flattening) in `after`, the explicit `after` wins and the
followup is created without a parent (`after_is_parent`). The response separates how many were attached, the parent, the ones left
alone, and the ones skipped, and each skipped followup comes with the command to attach it later (`fd parent <followup> <parent>`). A
version-26 server does not attach the default parent (the response has no parent lines — upgrade the server).

`fd show` (MCP `show`) also prints the family. A child card gets one line "부모: <id> (프로젝트 <p>) — state · title" (or "not in
the ledger" when the parent row is gone); a parent card gets "자식 n/m 열림 · 닫힘 k" (n open children (open · claimed), m in total,
closed = m-n) and the child list. The list carries the first 50 by creation time (ties by project, then id) and says "외 N" for the
rest - the counts always cover every child. Counts, list and body are read at one moment. On screen the child lines come after the
judgments within the output budget, and lines folded for the budget are added to "외 N" (the count line always stays). The family
coordinates go through the same workspace gate show applies to the requested card: children in a project outside this session's
workspace appear only as a "범위 밖 N" count, without coordinates or titles (they still count toward open and total), and such a
parent reads "부모: 범위 밖" (it does not mean the parent is gone). If the family could not be read the line says "가족: 미확인" with the
cause (it does not mean "no parent or children"). The REST `GET /api/v1/items/{id}` response carries it as `family` (`parent` ·
`parent_missing` · `parent_out_of_scope` · `open` · `total` · `out_of_scope` · `children` · `truncated`, coordinates as
`{project, item}`). `truncated` says the list did not carry every in-scope child, and the server clips parent and child titles at 200
characters (`title_truncated` when it did). A card with neither parent nor children gets no line. A response from an older server
without that field prints no family lines.

A parent with open (open · claimed) children is not picked anew - the children close first, then the parent (the wrap-up work).
Recommendation drops it with reason `open-children`, and `fd pick <parent>` (MCP `pick(item_id)`) is refused with 409 `open_children`
(nothing is written). The refusal carries the open-child count and commands for the first three (`fd pick <child> --project <project>`);
children in projects you cannot read appear only as a count (if only those remain, ask that project's owner, or a person detaches them
with `fd parent`). In a bundle pick, a parent in the lead refuses the whole bundle, and a parent among the members is the only one not
picked; a retry with the same key gets the first reply back even across a server restart (if the server could not record that reply, it
sends 500 `claim_unrecorded` instead, and calling again with the same key judges anew from the current state - members already held come
back as resumed). A parent you already hold is resumed as before. If the server is an older build that does not judge this (the pick reply
has no `pick_open_children`), the pick goes through and the reply starts with "a parent with open children may have been picked" plus
`fd pick <item> --project <project> --leave "<reason>"` that releases just an item this call newly picked (nothing for items already held;
bundle members whose reply cannot tell new from resumed get a note to check with `fd show` instead of a command). Finishing an already closed card again is 409 `item_closed` and writes nothing - the first close (judgment · reason)
stays.

Closing the last open child (finish or a board drop) does not close the parent; it makes it the parent's turn to close. That finish reply
ends with "the parent's n children are all closed - its turn to close", and what to do depends on who holds the parent: nobody holds it ->
`fd pick <parent> --project <project>`, then finish with a judgment body; this session holds it -> finish it; another session holds it ->
that session closes it. If that session is an already closed card that still holds the claim, nobody can pick the parent, so the reply says
a human should reclaim it with a reason (`fd claim release`) before it is picked. A parent in a project you cannot read appears only as a
count. The ledger gets one `item.children_closed`, and the
board card shows a "children n/n closed · turn to close" chip. If the same finish created a follow-up under the same parent, it is not the
turn yet. There is no notice to the parent's session yet (it goes to the notification ledger once that exists).

The session holding a parent (the coordinator) and the session holding one of its children (a worker) share one piece of work. So an
overlap between them carries a "same work: parent P, child C" note (pick · amend · board tail, and the CLI `fd pick` · `fd amend` tails
show the same line). It is only a note and the overlap is not removed: editing the same file is still a conflict to coordinate even
within one piece of work, so the overlap count and the end-of-turn "coordinate" prescription stay as they are. Cards in a project you
cannot read never appear in the note. Mixed with an old server or an old MCP, only the note is missing.

A person changes the parent of an existing card (there is no MCP tool for it):

```bash
fd parent kid ui                       # put kid under ui (if ui is a child, under ui's parent)
fd parent kid ui --parent-project web  # under a card of another project in the same workspace
fd parent kid --none                   # detach the parent (closed cards too)
fd parent kid ui --expect-none         # refuse if someone attached a parent meanwhile (409 parent_mismatch, nothing written)
fd parent kid --none --expect ui       # detach only while the parent is still ui
```

- Over REST it is `POST /api/v1/items/{id}/parent` with `{"project", "parent": {item, project?} | null, "expected_parent"?}`.
  Leave `expected_parent` out to skip the check; `null` means "had no parent", a coordinate means "had that parent". It is compared
  with the **current parent before the write** (to move a card from A to B, send A). If the flattened final parent already is the
  current parent there is no comparison and the result is "unchanged". The check comes after a missing card (404 `item_missing`)
  and before every other refusal of the judgement.
- Writers are account-bound device tokens (`fd login`) (the same rule as subproject pins). The shared token and
  anonymous requests get 403 `parent_forbidden`. Inside a session the write is attributed to that session.
- The result line is the actual before → after the server decided. If the card already has that parent it says "unchanged" and
  writes no ledger record and no board event. A retry with the same idempotency key is re-authorized and then gets the first
  response back (no record, no event).
- If the server is an older build that does not know parents, fd stops before sending (`/healthz` `item_parent`). A server that does
  not know the route (plain 404 or `no_route`) gets a different line from a missing card or parent (404 `item_missing` ·
  `parent_missing`).

Cards created from finish followups before the parent columns existed (before version 27) have no parent.
`fd migrate backfill-parents` finds the finishing card in the ledger records and fills it in as the parent. It writes "this card is a
followup of that finish" only when two independent pieces of evidence point at the same card; if either disagrees, or it cannot prove the
card at that coordinate is still the card from back then, it leaves the parent empty and lists the card with a reason (an empty parent beats
a wrong one).

- The primary evidence is what finish wrote in one transaction: the finishing judgment and its links. Exactly one judgment must link the
  followup card created at the judgment's time, and among that judgment's links exactly one card must not have been created then (the
  finishing card).
- The cross-check is the ledger records flushed separately after commit: a followup record (`item.followup_created`) pairs with the
  nearest earlier finish record (`item.finish`) of the same session, and that finish's followup count must match the records paired with
  it. If the two name a different finishing card or session, or only one exists, the parent stays empty.
- If a move (`fd move`) came into or left the followup's coordinate or the parent's coordinate after the record, the parent stays empty.
- A card with any parent record (`item.parent`), whatever its via (a person · finish's default parent · the backfill), is skipped. Followups
  of a finish from version 27 on carry that record from the start and are out of scope, a parent a person removed (`fd parent --none`) is
  never revived, and running it again writes nothing.
- The write goes through the same judgement as `fd parent` (same workspace · flattening to the root · a card with children · the child's
  `after`).

Like `import-sqlite` it opens the ledger directly, so a compose deployment runs it through the `migrate` service (`FD_DB` is the ledger,
so drop `--db` - `fdc` is the one from "Running on Postgres" below). It is one transaction under the global write lock, so the server's
writes wait meanwhile. Server writes wait for the lock only a few seconds, so on a large ledger whose "time inside the lock" in the output
goes past a few seconds, stop the server first (the preview holds the lock just as long).

```bash
: '1. Before running, check with fd version that this build has the verb: backfill-parents must be in the migrate= list. An older build
   prints nothing after fd api=, and its migrate drops the unknown subcommand and flags and goes on to bring the schema up to date - a ledger older than that build
   really gets upgraded, an equal one ends in "already current" (either way it looks like success without any backfill).'
fdc run --rm --no-deps migrate version
: '2. Preview: counts · chain depths · cards to fill (up to 200) · every emptied card (code · reason) · time inside the lock, the
   fingerprint and the apply command. It runs the same transaction to the end and rolls it back - no row changes (event numbers may
   still skip).'
fdc run --rm --no-deps migrate migrate backfill-parents --dry-run
: '3. Apply: pass the fingerprint to --expect as the command 2 printed. If the ledger moved meanwhile it rolls back and prints the current list and a new command.'
fdc run --rm --no-deps migrate migrate backfill-parents --expect <fingerprint>
: 'Undoing takes the same round trip (--restore --dry-run, then --restore --expect <fingerprint>).'
fdc run --rm --no-deps migrate migrate backfill-parents --restore --dry-run
```

- The count reads "items named by followup records N = filled + kept + emptied". Kept are cards that already have a parent record
  (`has_parent_history`), counted separately by whether they have a parent now or not (a person removed it, or finish skipped it).
- Emptied codes are, on the pairing side, `pair_missing` (no earlier finish record) · `pair_mismatch` (count or outcome disagree, or a
  record could not be read) · `parent_ambiguous` (committed records name two or more parents) · `uncommitted` (only rolled-back attempts);
  on the cross-check side `evidence_missing` (no judgment-side evidence) · `evidence_mismatch` (the two name different cards or sessions,
  or the judgment side has two or more candidates); on the identity side `moved_identity` (a move came into or left that coordinate after
  the record) · `card_changed` (the card at the parent's coordinate was created after the judgment); plus the refusal codes of the parent
  judgement, the same as `fd parent` above.
- The fingerprint binds the ledger's identity (a hash of the DB system identifier · database oid · name - not a secret) · the via, and per
  card the bucket · child · final parent · parent before flattening · code, in order. A fingerprint taken on a copy is refused on another
  ledger. If `--db` was given, the printed command carries the placeholder `--db <같은-대상>` there (the target URL is never printed) -
  replace it with the same value. Passing the placeholder as is is a usage error.
- The ledger gets one `item.parent` per card (via `backfill`, undoing is `backfill_restore`). It writes the ledger directly, so there is
  no session and the actor is `unknown`.
- Undoing detaches a card only while its last parent record is the backfill, its current parent is still the backfilled one, and no move
  came into or left its coordinate since the backfill. Otherwise it is skipped as `restore_skipped` and listed. A card moved after the
  backfill keeps the parent at its new coordinate - detach it with `fd parent --none`. A card that was undone now has parent records, so
  it is not backfilled again.
- A ledger at a different version than this fd is not opened. Exit codes: 0 = preview · applied, 1 = refused (version · fingerprint ·
  ledger) or failed (nothing was committed, or the server refused the commit - no row changes), 2 = usage, 3 = commit outcome unknown (no
  commit reply arrived - it claims neither committed nor not; run `--dry-run` again to check the ledger).

### Board notifications: `fd inbox`

A human action on the board or the CLI (choose · done · moving a column · comment · new card · a request · handing the card to
someone) and a parent's turn to close after its last child records one row in the notification ledger, in the same transaction as
the action. A refused action leaves no notification. The receiving accounts are fixed at write time: the account of the session
that holds the card now, otherwise the account that created the card. A request (a new card made with `status:human-ask`) goes to
every account that launched a coordinator session within 24 hours in that card's subproject (otherwise in the project). The acting
person's own account is not dropped - whoever pressed the button may own a coordinator session on another machine.

```bash
fd inbox                 # your account's unacknowledged notifications · cards back from the human's turn · recent human notes (inside a session: that conversation's share only)
fd inbox --json          # the same, as the server's reply
fd inbox ack 41          # acknowledge notification #41 by hand
```

You rarely need the manual ack: leaving a handling trace acknowledges it - the share of the account whose session left a judgment
(`note` · `finish`), a revision (`amend`), a claim (`pick`), a release of its own claim (`pick` leave) or a close on that card.
When another account claims the card or anyone closes it, that is recorded separately as "handled", not acknowledged, and it leaves
the unacknowledged count. A claim not bound to an account (a shared token, say) leaves other accounts' notifications alone - it
cannot tell who took the card. One exception: while the card has an open asked turn, the answers made in that turn (older notifications
with no turn binding included) belong to the asking conversation - a judgment (`note`), a revision or a release of one's own claim does not acknowledge them; `pick` (resuming a
card you already hold too, when you are the asking conversation), `finish` or the manual ack (`fd inbox ack` - typed inside a session it
is sent as that session's ack) clears them. Even `finish` acknowledges them only when the asking conversation closes the card or there is
no asking conversation to receive them (no asking session recorded, or it went quiet past the grace period); otherwise (the owner of the card's
claim, a close without a session) they are "handled". While anything is unacknowledged, MCP and CLI reply tails carry one line,
"보드 알림 미확인 n건, `fd inbox`" ("보드 알림: 못 읽었다" when the count could not be read). That line only goes to a coordinator session a
person launched (Claude Code opened in a terminal - the launch record the SessionStart hook writes); unattended sessions such as
`claude -p` or SDK workers never get it, and neither does a reply served from the cache while the server is unreachable.

**The asking conversation.** When a card enters the human turn, the conversation that receives that turn's answer (the asking
conversation) is the first of these that is a coordinator a person launched: the conversation of the write that opened the turn → the
asking conversation of the same card's previous turn (the one it was handed to, if handed off on the board - skipped when another
conversation dispatched the card again since) → the conversation that dispatched the card → the conversation that created the
card. A turn opened without a session, such as the board's "move to human turn",
goes to the conversation that dispatched or created the card. A worker's followup card inherits the conversation that dispatched the
original card (a followup of a followup inherits it too). A conversation is (device, conversation id): `--resume` and compaction stay the same conversation, `/clear` starts a new one,
and a pinned conversation qualifies by the launch observation recorded under that conversation id. Turns that entered as "no receiving
session" before this version stay that way - move them with a board handoff. **Right after upgrading to this version, a coordinator
conversation that is already running has no launch observation until its next SessionStart (new session · `/clear` · `--resume`), so it
does not qualify as the asking conversation** - turns opened in that window can become "no receiving session"; relaunch the coordinator
once after upgrading, or move such a turn with a board handoff.

**The asked-turn gate.** While the card has an open asked turn and the asking conversation is alive (last observation + 15 minutes - a
device observation gets 120 more seconds), only the asking conversation handles the card: a new claim (not a resume), `finish`, a label
write that changes the human state, ends the turn or asks again, and the manual ack of that turn's answer. Another session's write is
refused with 409 `asker_only` and writes nothing - the reply says whose share it is, until when that conversation is taken as alive,
and what to do. The receiving session skips the card. The refusal releases nothing, so drop a claim you hold with `fd pick --leave` and a
landing lane you hold with `fd land --leave`. Once the asking conversation goes quiet, the same request goes through after the grace
period (the refusal is not kept in the idempotency record). A person can end the turn by moving the card on the board. What passes: the
asking conversation (`--resume` with the same cc and that conversation's subagents too), `finish` by the owner of the card's claim
(the card's current conversation - with that account's device token when an account opened the card - or a sibling card with the same
ledger cc on the same account and device), writes without a session (a person's shell, board actions), a turn with no asking session
and a turn past its grace period. An
unattended worker with its own cc is not the asking conversation and is refused - the coordinator conversation that launched it wraps
the card up. A bundle claim is a 409 as a whole when its lead is refused; a later member is left out of a partial success
(`asker-only`), and the `fd pick` recommendation drops such cards with the rejection reason `asker-only` as well. The worker close hook's
replay sends a single `finish` carrying the blocked turn as `expect_turn` (no claim or label removal first - so it cannot revive an
ended turn), and if the turn ended, was asked again or the card was already closed in the meantime it gets 409 `turn_changed` and does
not close the card (it only sends that to a server with the gate marker - `asker_gate` in `/healthz`). A bundle that does not know which
turn blocked it is not sent; it is handed off. `fd pick` and `fd finish` go through the same session-clue check as label writes too - if
an `FD_SESSION` inherited by another conversation points at a different session than that conversation's harness session variable, they
send nothing. Codes and fields are in the
[Tool reference](docs/reference.md), "The asked-turn gate - refusal codes and the split inbox".

**Inbox per conversation.** `fd inbox` called inside a session shows only that conversation's share - it sends the harness session
variable's conversation as is (if the ledger has no session for it, the server answers 404), and with only `FD_SESSION` it sends that
session's current conversation. If `FD_SESSION` cannot be found or points at a different conversation than the harness session
variable, or that session has no conversation, it does not read and ends with 1 (handing a session that cannot be split the whole
account would read someone else's answers as its own - with no conversation the line also says a person's shell can unset
`FD_SESSION` and call again). A person's shell with no clue is not split and gets the head line "계정 전체
열람(가르지 않음)" (whole account, unsplit). Cards another live conversation
asked (returned cards, that turn's answers, that card's human notes) are hidden and counted in one line, "이 대화의 몫만 보인다 - 살아 있는
다른 대화가 물은 카드 N장은 숨겼다" (only this conversation's share is shown - N cards asked by another live conversation were hidden). Cards
with no asking session, or whose asking conversation went quiet (the queue), are not this conversation's share either: they are hidden
and counted in one line, "대기열(받을 세션 없음) n장 · 미확인 m건 - 이 대화 몫이 아니다. 맡으려면 fd board 에서 보고 pick" (queue, no
session to receive: n cards · m unacknowledged - not this conversation's share; to take one, look in fd board and pick it). That holds
only when the new `fd inbox` sends `queue=hide`; an old CLI that does not send it still gets those cards under "받을 세션 없음 - pick 하면
맡는다" (no session to receive - pick to take it). An old notification with no turn binding follows its card's share when the card has an
open asked turn (the same conversation the ring goes to); notifications outside a turn or of an ended turn all show. A handed-over
card's line gets "넘겨받음(보드) - 이 대화에는 앞 맥락이 없다, 카드 본문 · 판단부터 읽어라" (handed over on the board - this conversation
has no earlier context, read the card body and judgments first). The unacknowledged count is this conversation's share, with the
account-wide count (other conversations' share included) given separately - unacknowledged notifications on hidden cards are counted
in the hidden line. The reply tail's "보드 알림 미확인 n건" is account-wide (other conversations' share included). When the candidates to
split reach the read cap, one line says so. Against an old server that does not split, one line is added: "이 서버는 수신함을
대화별로 가르지 않는다(/fd-update) - 다른 대화가 물은 카드의 답도 보인다" (this server does not split the inbox per conversation - answers to
cards other conversations asked show too); with `--json` it goes to stderr and stdout stays the server's reply.

**Handing over the receiving conversation.** On the server board a person hands an open asked turn's receiving conversation to another
coordinating conversation - from the card detail's "Receiving conversation" section (with no session to receive it opens by itself with
the recommended candidate picked; cards the same conversation asked go together with "Hand off all n cards this conversation asked") or
from the kanban head line "Cards without a receiver: n · oldest t" (click it to pick queued cards one by one and hand them over together).
It works even while the asking conversation is alive (candidates are judged by the receiving accounts after the handoff and by whether
the doorbell reaches them after it - the same check as the handoff write); the confirmation dialog shows the receiving conversation and whether the doorbell
reaches it, the current asking conversation's last sighting, whether it is alive and a /clear hint, and any claim it releases - [Hand
off] rereads the candidates first, so the dialog shows the values of that moment. Conversations are told apart by the whole device and
conversation id (a /clear pair sharing a label gets the whole conversation id added to its name). For a held card the button is
"Reclaim and hand off", and reclaiming the claim and handing over are one transaction - a release the dialog did not show is never sent.
Up to 50 cards go in one handoff and the remaining count is shown. If the card changed meanwhile
(409) the section is redrawn with the current values and the person presses again. After the handover that turn's answers ring only the
new conversation, and the old conversation's handling of that card (a `pick` after the new conversation took it and the manual ack of
those answers included) is 409 `handed_off`. Even when the card is handed to the new
conversation of the same session after /clear, a late request sent by the conversation before /clear cannot close it - `fd` and MCP send
the conversation that made each write. When another session `pick`s a card with no
session to receive, that conversation becomes the receiver. Over REST it is `POST /api/v1/handoffs` · `GET /api/v1/receivers`
([Tool reference](docs/reference.md), "Reading the receiving session").

- Notifications belong to an account, so only an account device token (`fd login`) reads them. On a shared-token or no-auth
  ledger the server answers 403 `notification_forbidden` (before looking at the idempotency key, body or query), `fd inbox` ends
  with 2 and one line, "계정 없는 원장 - … 사람 노트 · 돌아온 카드는 서버 보드의 카드에서 읽어라" (an accountless ledger - read person
  notes and returned cards on the server board's cards), and the tail has no line.
- When the server is unreachable it fails instead of showing a cache - so a stale "0 unacknowledged" never hides new work. A
  manual ack is not queued for later either.
- Against an old server that does not know this, it ends with 2 and "이 서버는 fd inbox 를 모른다(옛 판) - 서버를 올려라(/fd-update)"
  (upgrade the server).
- One doorbell wakes a session, the ledger's: for actions on the server board, from fd or over REST, the ledger picks the receiving
  session and `fd agent` on that session's device rings it (see "Session doorbell" below). The local Python board (`board/`), which
  rang its own actions right away, was retired in 0.104.
- A new card made without a session (a person's `fd add`, REST `POST /api/v1/items`) gets its first 201 again when the same key
  is retried, even after a server restart - the first reply is stored in the same transaction as the card and its notification.
  An `fd add` run inside a session that cannot open that session (`--cc-session` or a session environment is present) sends no
  card and ends with 1, so it is never announced as a person's sessionless new card.
- REST: `GET /api/v1/notifications?project&state=unacked|all&limit&before` · `GET /api/v1/notifications/{id}` ·
  `POST /api/v1/notifications/{id}/ack` (the body `{"session_id"}` is optional - when sent, only the device that opened that
  session may use it), and the inbox `GET /api/v1/inbox?project=P` (the same reply with `&view=notifications`; with
  `&for_cc=<cc>` it is split to that conversation's share and carries `scope`; adding `&queue=hide` hides the queued cards too and counts
  them in `scope.queued` · `scope.queued_notifications`). Every inbox request is checked against the
  notification surface first (403 `notification_forbidden`). After that a broken query is 400 `bad_query`, any of the old receiver
  lookup's arguments (`item` · `machine` · `legacy`) is 410 `inbox_gone`, a `view` other than a single `notifications` is 400
  `bad_view`, a `project` that is not a single value without surrounding spaces is 400 `bad_project`, a `for_cc` that is not a
  single value without surrounding spaces, or a `queue` that is not the single value `hide` or comes without `for_cc`, is 400
  `bad_query`, and a conversation the ledger does not know is 404. The per-card
  receiving-session lookup (`?item=`) and the per-machine receiver list are gone since 0.104 - the server board's card detail shows
  which session a card's notification goes to ("알림이 갈 칸").
- Each notification in the list (and the single read) carries who rings it (`ring_by` - `ledger` is the ledger's doorbell,
  `outside` means the ledger does not ring it) and the delivery fields for your share: `delivered_at` (first delivery),
  `delivered_rung` (the rung it went to) and `delivery: {state, minutes, rounds}`. `state` is `ringing` · `delivered` · `unread`
  (delivered but not acknowledged for over 15 minutes - "안 읽힘 N분", `minutes` counts from when the notification was made) ·
  `unknown` (the write broke off - "전달 불명", delivery unknown) · `waiting` ("전달 대기" - no session to receive it, or every try
  failed) · `acked` · `handled` · `none` (only the acting session was there, so nothing rang). With `ring_by: outside` (in-server
  calls and notifications written before the 0.104 switch), `delivery` is null (not measured). The server board shows the receiving
  side of what you sent as a person: a line "보낸 알림: 안 읽힘 a장 ·
  전달 대기 b장" (sent: a cards unread · b cards waiting) and card chips (전달 대기 · 전달 불명 · 안 읽힘). It never shows which device or
  session received it.
- Device stream: `GET /api/v1/stream` (account device tokens only) pushes your account's new notifications over SSE. The first
  frame is always `ready` (version `v` - now 2, cursor, ping interval, retry interval), then one `notify` line per new notification
  (`id`, `project`, `item`, `ring_by` - no body), one `plan` line without an `id` when this device has tries to ring (the signal for
  `fd agent` to read its try list again - it does not move the cursor), and `: ping` every 20 seconds. Reconnect with the last `id` you got as `Last-Event-ID` and the open
  notifications from the gap come again in id order (more than 200, or a cursor ahead of the server, gives one `resync` line -
  reconcile with the full unacknowledged list). The stream is a hint: the unacknowledged list is the source of truth, so reconcile
  with it on every connect. Revoking the device, replacing its token or disabling the account cuts open streams within a second of
  the commit, and the same token cannot reconnect (401). A role change cuts them too, but the same token reconnects. When no request
  authorized with that device's token has arrived for more than four minutes, the server cuts its streams (`: bye unheard`) - a live
  `fd agent` uploads its session list every minute and normally stays connected, and if it is cut it soon reconnects and re-reads
  its unacknowledged notifications and attempts. Another receiver that never uploads a session list ends up reconnecting every four
  to five minutes. One device keeps at most four streams; a fifth pushes out the oldest. When the server's stream slots are full the
  answer is 503 `stream_full`, while the server is shutting down 503 `server_draining`, when it briefly cannot admit you 503
  `stream_retry` or `stream_unavailable`, and when the admission recheck cannot get a ledger slot in time (5 seconds) 503
  `auth_unavailable` (all with `Retry-After`). A request that carries a body gets 400 `stream_body`. Whether a
  server knows this stream at all is the `device_stream_v` field in `/healthz` (now 2 - from 2 on there are `plan` and the device
  API; without the field, a 404 could come from the server or from a proxy in front of it). Server-side counts are the
  `flightdeck_device_stream*` and `flightdeck_db_begin_seconds` series in `/metrics`.

### Session doorbell: `fd agent`

A notification that only sits in the ledger stays unseen until the receiving session wakes up for another reason. `fd agent` is
a resident process that rings the ledger's notifications into this device's receiving sessions (Claude Code sessions a person
opened) as one doorbell line. The server picks which session to ring, per account; the agent on that session's device writes one
line to the session's socket and reports the result back to the server.

```bash
fd agent install         # set it up as a user service (macOS LaunchAgent · Linux systemd --user); running it again only fixes what changed
fd agent status          # whether it runs · service · version · per server: connection · generation · unreported · unacknowledged · sessions (ends with 1 when off)
fd agent uninstall       # stop the service and remove its definition (keeps identity · state · receivers · log)
fd agent run             # run it in the foreground without a service (ends on Ctrl-C · SIGTERM)
```

- **Install once and it runs by itself.** `fd agent install` sets up a user service that starts at login and after a reboot and
  restarts within 30 seconds when it dies - on macOS `~/Library/LaunchAgents/com.<user>.flightdeck-agent.plist` (log
  `~/Library/Logs/<label>.log`), on Linux `~/.config/systemd/user/flightdeck-agent.service` (log
  `journalctl --user -u flightdeck-agent`). It needs no admin rights. It ends with one line, `AGENT_READY label=… root=<version> pid=…`
  or `AGENT_INSTALL_FAILED: <reason>`. It rewrites only what changed, and when the version to run and the definition are unchanged
  (including pinning, unpinning and a launch script update) it leaves the running agent alone (`(그대로)`, unchanged). When an
  `fd agent run` started by hand (an older version included) is running, the service waits for it to end and install ends with
  "손으로 띄운 agent(pid N)가 돈다 - 내리면 서비스가 이어받는다" (an agent started by hand, pid N, is running - stop it and the service
  takes over). When the definition path holds a file this service did not write (such as a service set up by hand earlier), install
  refuses instead of overwriting it. On macOS the service shows up as `sh` under System Settings › General › Login Items
  (the launch script runs under `/bin/sh`). To keep it running after you log out on Linux, turn on `loginctl enable-linger` yourself.
- **It follows the plugin version.** The service runs the plugin version that `root` points to in
  `~/.local/state/flightdeck/agent-service/` (`agent-service-<hash>` when `FD_STATE_DIR` is set). Opening a session of a newer
  version makes the SessionStart hook write that version as the candidate (`next`); within 30 seconds the running agent runs that
  version's `fd agent selfcheck` on the side, and when it passes it moves `root` and exits (the service starts the new version).
  When it fails the agent keeps running the old version and status · doctor print "새 판 … 이 검증에 졌다" (the new version failed
  its check) - the same version is not checked again (`fd agent install` in a session of that version checks it again), and moving
  to a higher version clears that record. The version
  only moves up, and when the version it points to was removed, a hook of any version offers its own. `--pin` pins the version (also
  needed to go back to a lower one) and `--dev` installs a repository checkout as is (the version does not move). When its
  executable changes the agent exits too and the service starts it again.
- One agent per state folder (`FD_STATE_DIR`, otherwise `~/.flightdeck`). A second one ends with 1 and "다른 fd agent 가 이 상태
  폴더에서 이미 돈다" (another fd agent already runs on this state folder). It runs separately for every server entry in the
  settings that has an account device token (`fd login`) - not on a shared-token or no-auth ledger. One server's failure does not
  hold up another, and when `fd login` · `fd logout` change a token it reconnects or stops that server. It runs on macOS and Linux
  only (on Windows it ends with that reason). `FD_LOG=debug` gives a detailed log. For a plain `http` server off loopback it uses
  that address's plaintext consent as is ("Self-hosting without a certificate").
- **`fd agent status`, `fd doctor` and the session banner report "off" the same way**: when not installed, "fd agent 꺼짐 - 초인종이
  안 간다(fd agent install 로 사용자 서비스에 건다)" (fd agent is off - no doorbell goes out; set it up as a user service with fd agent
  install); when installed but not running, "서비스 … 이 깔렸는데 안 돈다(로그 …)" (the service is installed but not running, with the
  log location); when only the definition file is left, its location and install · uninstall. doctor prints these in the machine
  section with `!`, and "fd agent 켜짐 - 서비스 <label> · 판 <version>" when it is on. The first line of SessionStart for a receiving
  session attached with a device token also gets a short "off" · "restarting" tail. `fd setup` points to `fd agent install` in its
  "■ 보드 알림 초인종(fd agent)" (board notification doorbell) section. When on, status prints one line per server: connection (when stopped, the reason - a
  revoked token means `fd login` again) · when it connected · gen · unreported · permanently gone · unacknowledged · sessions (how
  many were left out above 64) · warning (that sessions the server refused - such as a session of another device on the same
  account - were left out of the list, unreadable receiver files and the like).
- **Receiver files**: the fd hooks (SessionStart · UserPromptSubmit) write the session's receiving address to
  `<state folder>/sessions/<server name>/<session id>.json` as they open the session, and the agent uses that file to reach the
  session the server picked. They write only when all four hold: the hooks and the agent use **the same state folder** (the same
  `FD_STATE_DIR`) · the settings (`config.json`) have a **server entry** (`FD_URL` alone is not enough - the server name is the
  folder name) · a **person opened** the Claude Code session (see "Person-opened sessions" below - not `claude -p`, SDK workers or
  other harnesses) · `CLAUDE_CODE_MESSAGING_SOCKET` is a real socket. If the server is unreachable and the ledger session id is
  unknown, nothing is written and the next prompt writes it. When the session ends (SessionEnd - `/clear` · exit · resume, whatever the reason) it leaves an end marker, and the agent removes a dead session's
  file after an hour. Folders are 0700, files 0600, and someone else's file or a symlink is not read. This file is the only
  receiving address - nothing goes to the ledger - and it is the same whether or not the old board settings folder
  (`~/.config/flightdeck-board`) is still there. The result goes at the end of the coordinator session banner's first line:
  ` · 이 세션: 프로젝트 조정(보드 알림 받는 곳 등록됨)` (receiver registered) - `건너뜀` (skipped) when there is nothing to write
  there (no server entry in the settings · the server was unreachable so the session id is unknown · an OS fd agent does not run on ·
  a later turn already wrote it), `등록 못 함` (could not register) when writing failed (folder · lock · write failure, no socket at
  the socket path). "Registered" means it was written where the agent reads, not that a ring was confirmed - whether the agent runs
  is `fd agent status`.
- **Person-opened sessions**: the hook measures once whether a person types the prompts in this session. An interactive terminal
  session (`CLAUDE_CODE_SESSION_ATTENDED=1`) is yes, a session launched with `claude -p` is no, and a session launched **directly** by
  a known desktop wrapper (the environment's `CLAUDE_CODE_ENTRYPOINT` and the executable name of that Claude Code process's parent
  form one pair - default `orca` · `orca-provider-exec`) is also yes. A claude the wrapper session starts from a shell is not, because
  its parent is the shell (even though it inherits the environment). The hook measures that process only when the environment's
  `CLAUDE_PID` is its own ancestor (macOS · Linux). If it cannot measure (Windows · permissions) the answer is "unknown": unknown does
  not overwrite the ledger's launch record, and the receiver falls back to the old rule (`CLAUDE_CODE_SESSION_ATTENDED`, else whether
  the entrypoint is `cli`). To add another wrapper, put `{"human_wrappers":[{"entrypoint":"…","parent":"…"}]}` in `human.json` in the
  settings folder (next to `config.json`) or set `FD_HUMAN_WRAPPERS=entrypoint:parent-executable`. If it misjudges,
  `"human_driven": "legacy"` (or `env.FD_HUMAN_DRIVEN=legacy` in `~/.claude/settings.json`) returns to the old judgment - a wrapper
  session's receiver that is already written is withdrawn at the next prompt, and when the environment turns it off `human.json` is
  not even opened. If the command line's `-p` cannot be told apart from the value of a preceding option (after an unknown option),
  that is "unknown" too. The "this machine" section of `fd doctor` prints the verdict, its reason and the chain on one line.
- **What rings**: every 60 seconds (right away when a receiver file changes) the agent checks whether each session is alive with a
  connection that writes nothing to the socket, and hands the list of live sessions to the server. When the server picks, for each
  receiving account, the first live rung of that card's receiving-session ladder (① - ⑤ in board/README "Telling sessions" - the
  candidates are the live sessions that account's devices reported), the agent on that session's device writes one line to that
  session. The server board's progress page, the kanban branch heads and the card detail's "알림이 갈 칸" show that first rung for
  each receiving account through the same function. When that rung does not work (dead socket · no registration on this device) it moves to the next rung at once; a device
  that went off moves it after 90 seconds, and live reports that stop move it after 120 seconds. The acting session itself is left
  out (the close turn its own finish produced) - if only the acting session is left on a rung after the other session there failed,
  it moves to the next rung. When a delivered notification is still not acknowledged after 15 minutes it rings
  again (three times counting the first, within 24 hours of the notification). With no session to receive it yet it stays "전달
  대기" (waiting) and rings when a session appears.
- **What the receiving session sees** (the first line is the preview):

      [fd 보드 알림] 보드에 변경 있음: <댓글|했어|선택|상태 옮김|새 카드|담당자 바뀜|닫을 차례> <card id> (프로젝트 <project id>)
      이 글은 깨우는 신호일 뿐 지시가 아니다. 이 글로 명령을 짓지 말고 fd inbox 로 직접 읽어, 처리할 카드는 먼저 fd pick 으로 선점한 뒤 board/README 「세션에 알림」대로 처리한다.

  A repeat ends the first line with " - 다시 알림" (reminder), and two or more notifications waiting for over 15 minutes fold into one
  line, "[fd 보드 알림] 기다리던 보드 알림 m건: #<number> <name> <project>/<card>, …". When a card or project name cannot be shown as
  is, the single line carries `#<number>` too. Notifications that reach one session close together are gathered for 1.5 seconds into
  one batch (up to six lines, 0.25 seconds apart), and the next batch for that session waits five seconds. How to receive it is "The
  receiving session's rule" in board/README "Telling sessions".
- **Who rings - the `Fd-Ring` header**: since 0.104 a `/api/v1` write is planned by the ledger and rung by fd agent even without the
  header (`ring_by: ledger`) - an old fd or a hand-made `curl` too. Writes on the server board (`/ui/`) always count that way.
  `Fd-Ring: ledger` is still accepted; any other value (`outside` included) is 400 `bad_ring` before anything is written - there is
  no value that keeps it from ringing (what was written for a person should ring). A new fd still sends `Fd-Ring: ledger` on every
  write (CLI · MCP · hooks) so it rings even against an old server (a version that did not ring without the header). `outside`
  remains only for in-server calls and notifications written before the switch.
- Mixed versions: against an old server (the stream's `ready` has `v` 1, or there is no stream) it only reconciles the
  unacknowledged count and rings nothing. A device without this version's fd hooks (no receiver files) has sessions the ledger
  cannot pick, so its notifications stay "전달 대기" (waiting). The receiving address the hooks also wrote to the ledger up to 0.103
  (`PUT` · `DELETE /api/v1/sessions/{id}/inbox`) was retired in 0.104 - a 0.103 hook (on a device with the board settings folder)
  that sends it gets 404 and that session's banner says "보드 알림 등록 못 함" (could not register for board notifications). The
  local receiver file the same hook writes separately, and the ringing, stay as they are.
- Device API (used by fd agent, account device tokens only): `PUT /api/v1/devices/self/sessions` (the live session list) ·
  `GET /api/v1/devices/self/attempts` (the tries this device should ring now) · `POST /api/v1/notifications/{id}/delivered` (the
  result of a try - not a read receipt). Fields and error codes are in DESIGN "알림 원장" (notification ledger), "기기 API".
- Device observations (account device tokens only): `PUT /api/v1/observations` takes a full snapshot of one repository as one device
  sees it. Whether a server takes it is `observations` in `/healthz`. Fields, limits and error codes are in DESIGN "기기 관측" (device
  observations).
  - fd is the sender. People call `fd observe` (`--all` · `--dry-run` · `--json`) and see the local state with `fd observe --status`
    (automatic observation on or off · observation git runs in the last minute · backoffs · the last attempt and skip).
  - **Automatic observation is off by default.** Turn it on with `fd observe --on` (or `FD_OBSERVE=1`) and the hooks (SessionStart ·
    PostToolUse · Stop) start an observation child (`fd observe --background`), and pick · finish · land · `fd project sub` upload once
    before the request (within 3 seconds). Automatic observation runs on linux · darwin only. `fd observe --off` turns it off.
    `FD_OBSERVE=0` wins over the on file **only in processes that see that environment** (that shell's hooks and commands) - an `fd agent`
    running as a service does not see the shell, so turn the agent off with `fd observe --off`. A person's `fd observe` runs even while it
    is off.
  - Automatic observation throttles itself: the hook waits 60 seconds after the last attempt per repository, the pre-request observation
    waits 30 seconds after the last upload, an unreachable server, an unknown result or a failed collection backs off from 30 seconds,
    doubling, up to 5 minutes, and observation git across this whole device stays within 60 runs a minute. The hook child logs to
    `${FD_STATE_DIR:-~/.flightdeck}/obs/child.log` (one older file is kept past 256 KiB).
  - It goes only to the server this repository opened a session with (the same host with a different base path is a different server),
    only with the **account device token** stored for that server's address. With a shared token, an `FD_URL` · `FD_TOKEN` override, no
    session opened (within 7 days), no stored token, or a repository re-cloned at the same path it sends nothing (and runs no git). After
    re-cloning, run `fd open` once.
  - First use: open a session in that repository once, upload once by hand, then turn it on.
    `( set -eu; cd <repository>; fd open; fd observe; fd observe --on; fd observe --status )` - if `fd observe` does not upload (exit 0) it
    stops there and automatic observation stays off.
  - While `fd agent` runs, it takes over automatic observation: while that server accepts its session list and so confirms ownership (last
    confirmation within 90 seconds) it uploads each repository that opened a session with that server in 7 days every 30 seconds while
    active and every 5 minutes otherwise, and the hooks wake the agent instead of spawning a child. While wakes keep coming each repository
    uploads roughly every 10 seconds (the per-repository recent-attempt threshold). If ownership stays unconfirmed for over 60 seconds,
    hook children · pre-request observation run instead.
  - If an agent in another state folder with the same device id wins (`fd doctor`'s "lost this device to another run"), the hooks of this
    folder start no observation - the winning agent serves only the repositories that opened sessions in its own state folder.
  - An agent running as a service does not see the shell's `FD_OBSERVE` - its automatic observation follows the on file (`fd observe --on`
    · `--off`). `fd observe --status` · `fd doctor` report the agent's effective state carried in its heartbeat rather than the shell
    value, and add one line when the two differ.
  - **The observation shadow** (server `FD_OBS_SHADOW=<device id>`, off by default) compares, in the background, the observations of one
    device that also sees the repository through the mount against the git the server reads itself, and counts the result. Judgments and
    responses do not change. Read the totals with `fd doctor --observations [--project P] [--days N]` (1-14, default 7) - per axis the
    planned · equal · differ (moved) · failed · not run · lost counts and the match rate, and per criterion row the value · **denominator** ·
    bound · verdict (pass · fail · undecided · n/a). A zero denominator, a count under the minimum, planned not matching the sum, more than
    5% excluded, coverage (time the server was actually awake) under 6 days, or more than 20,000 lines is **undecided** (never folded into
    pass). The coverage bound is 6 days whatever the window, so if the server's machine slept a lot, widen `--days` (up to 14) until it covers
    6 days. Batches of another version (`shadow_v`, now 6) are counted separately, outside the totals and coverage - version 4 is the
    first to count another device's share as quiet (silent since its last observation, with no new device stream since then and none attached when the pick captured the cards),
    and version 5 is where the server cuts the stream of a device it has not heard from for over 4 minutes, so a device asleep behind a front
    proxy no longer counts as attached, and version 6 raises a device's last-seen time on every device-token request, so a device that only
    calls REST after its stream dropped no longer counts as quiet. A server upgraded to a new version fills the 6 days of coverage anew. The missed-overlap criterion (S4) counts only pairs that overlap because of the git share; pairs that overlap on footprints alone
    are shown separately (outside the denominator). Only an admin account's device token reads it - the shared token, no auth and members get 403
    `obs_shadow_forbidden`. The server never returns raw paths, branches or worktrees, only fingerprints (the first 12 hex of
    `sha256(project ‖ 0 ‖ raw)`). With `--resolve` the recent disagreements' fingerprints are matched **in that device's repository**
    (worktrees · branches · `git ls-files -co`) with the same formula and the raw text is printed on this screen only - the server still gets
    the same single GET. The recent disagreements are the server's current version only.
  - **Device observation ledger**: while automatic observation is on (and for a person's `fd observe`) every attempt · skip (lock busy ·
    budget · git budget · fresh · backoff · hook reservation · agent target re-check · a pre-request observation dropped for lack of time
    included) · agent upload (whether the target was active and the wait from becoming eligible to the upload) · agent CPU (getrusage delta
    every 5 minutes) · agent start is appended as one line to `${FD_STATE_DIR:-~/.flightdeck}/obs/<destination>/ledger/YYYYMMDD.jsonl` (one
    file per UTC day). A line stays under 512 bytes and carries only reason codes, counts, a repository key hash and the scope (ops · lab) - no
    paths or raw text. Writing never blocks a hook's return, the agent's start or its heartbeat - a line that overflows or fails is carried as
    a lost count on the next line. When a day reaches 8 MiB one cap line is written and that day stops (it shows as a gap), and 15 files (a
    full 14-day window) are kept. Nothing is written while it is off.
  - `fd observe --tally [--days N] [--json]` (1-14, default 7) reads that ledger per server entry (creating no file or folder) and reports
    the p95 of observation git per minute (minutes with git only) and the share of minutes over 20, the active-target wait p95, pre-request
    observation results and the share lost to budget · lock · busy · deadline (also without fresh skips), the `stale_seq` · `obs_seq_reused`
    counts, agent mean CPU and coverage, then judges D1-D5: D1 git per minute p95 ≤ 60, D2 active-target wait p95 ≤ 60 s (500+ uploads), D3
    pre-request observation lost ≤ 5% (100+), D4 `stale_seq` · `obs_seq_reused` 0 (the denominator is the answers where the server checked
    the sequence - 200 load results and 409 `obs_seq_reused` only), D5 agent CPU < 1%. D2-D4 are shown separately for ops and lab, and only the
    device and ops rows decide the default. Coverage under 6 days (the same absolute bar as the server shadow), an unreadable ledger or state
    file, a capped day, lost lines, observations by an older fd that does not know the ledger, unreadable lines, a zero denominator or a count
    under the minimum are **undecided** (never folded into zero). Exit codes: 0 pass, 1 fail, 2 usage, 3 undecided, 4 unreadable config.

### 4 skills

| Skill | When |
|---|---|
| `/fd-setup` | First time on a machine — decide server vs. client, install and start only what is missing |
| `/fd-pickup` | Starting a session — board → recommendation → claim → read the linked judgments |
| `/fd-handoff` | Wrapping up — judgment, followups, close and release in one call |
| `/fd-update` | Bring server, plugin and DB up to date |

Every parameter and the habits that go with them are in the [Tool reference](docs/reference.md).

### Kanban board

The web board where a person sees the queue as a kanban and answers on the spot is a single one, the server board (below). Columns
come from labels (`status:running` · `status:human` · `status:human-done` · `status:human-ask`; the old names `status:owner*` are
still read); cards are drawn from convention lines in the body (`미리보기:` · `그림:` · `커밋:` · `사람:` · `선택:` …). Sessions
receive the convention as one line of the MCP instructions. **The server builds and checks the card convention** - decisions and
person · preview · link · commit lines go through the `decision` · `lines` fields, and a hand-written new decision form, a malformed
line or a non-canonical `status:` label is refused with 400 `card_convention` (what it guarantees is the form of the result).
**A new card with a decision field (add · finish followup) is put into the human turn (`status:human`) by the server** - no separate
human-state label is needed, and the default assignee and the turn record are set together with the card (response `turn: "entered"`,
`fd add` prints 「사람 차례로 들였다(결정 칸)」 - put into the human turn). A card that already has a human-state label is left as is, and a
card that gets a decision through amend is not put in (move it on the board).
The full card body convention, person actions and session notification rules: [board/README.md](board/README.md).

A card with a running worker launched by the coordinating conversation carries a "Workers N" chip (a run with no end heard for a day shows a
dashed "Worker end not heard"). The chip is **display only** - a separate plugin hook (`fd hook worker-run`, async) reports run start and end to
the server's display-only routes, which the server takes on a connection pool and request limit apart from the business ones. If the display is
off or failing, tags, closes and responses stay the same. The hook only reports to a server whose `/healthz` carries the `worker_runs` mark, so
an older server never spends business request budget on it (design: "작업자 run 은 표시다").

**The local board was retired in 0.104.** The Python board each device ran on its own before (`board/board.py`) and its install
script (`board/install.sh`) are not in this version. An old bookmark `/index.html?project=<id>&item=<id>` on the server board's
host · port forwards to the server board's `?project=<id>&item=<id>` (the board address from `fd whoami`; 303 - opened outside the
board address, it goes through the same place inside it). The forward only happens when the request reaches the server - a bookmark
pointing at the old local board's port (7430 by default, or the `tailscale serve` path that exposed it) has nowhere to go once that
board is taken down, so change its address to the server board address. On a device that had that board installed, clear what is
left by hand - a plugin update does not remove it:

- The launchd agent `com.<user name>.flightdeck-board` - take it down (`launchctl bootout`) and remove its plist in
  `~/Library/LaunchAgents/` and the log `~/Library/Logs/flightdeck-board.log`.
- The board settings folder `~/.config/flightdeck-board` (access settings · links file). Nothing reads it any more, so leaving it is
  harmless, but an `fd-update` chain installed by 0.103 or earlier calls the install script the new version no longer has when this
  folder exists, and stops - move or remove it before updating with that chain (`fd-update` skill "Update").
- The `tailscale serve` route that published the board port (7430 by default) on the tailnet - find the route pointing at that port
  in `tailscale serve status` and turn off only that one (other routes are shared settings; leave them).

**Server board.** The server serves the kanban at its root (`/`) - nothing to install; open the server address in a
browser and it appears after you sign in. Four columns (waiting · human turn · running · done); each card shows a status slot and the wait (human turn) or age
on its top line, then the title, the next action (the first `사람:` line · a decision's recommendation), a work line ("작업 중 · 신호 3분 전" -
red once the signal stops), one assignee note (「담당 OO」 when someone else owns it, 「담당 없음」 (no assignee) on a human-turn to-do
with nobody assigned, 「담당 미확인」 (assignee unknown) when the ledger could not be read - nothing when it is yours), and at most two chips
(blocked · close declaration · 「12/14 다시 봄」 (revisit) for a `fires:` date · sent notices). Author · id · times · other labels sit in the
card detail's 「자세히」 (details). A done card is its title · "3일 전" · a dropped mark and its family chip (the 「후속 N개 열림」 follow-ups
still open after it closed) only, and the returned cards of the human-turn column fold below as 「Claude 가 받아 감 N」 (taken by Claude).
On a phone-width screen the status strip is a column tab bar (it wraps onto two lines so every tab shows) - one column at a time, human turn
first; a column tab only switches the column and keeps the filters and saved view, and changing a filter keeps the chosen column - and
cards move with the drawer's 「옮기기」 (move). The first screen is "my turn": the human-turn cards assigned to you (claimed running ones too), longest
waiting first, one row each (wait · status slot 「고를 것 · 할 일 · 읽을 것」 (to pick · to do · to read) · title · next action · 「열기」
(open)), and two panels below show the whole project before filters - 「Claude 가 하는 중」 (Claude is working on) and 「막힘 · 방금 한 것」
(blocked · just done; the cards you created that came back come first as 「반영됨」 (answered), whatever the search or filter). A clipped list shows
"shown / total" in the panel header and a 「외 N장 보기」 (N more) line that leads to the rest. The status strip on the tools row (my turn ·
blocked · running · waiting · done) counts **before filters**, regardless of the current filter (a count it cannot know reads 「미확인」), and
pressing it goes to that view without filters (my turn and blocked to "my turn", a column to that column of "all"); 「전체」 (all) in the
「보기」 (view) menu or `?view=all` widens it too. Clicking a card opens its body, decision bundle, full
judgments and revision history. You can act right there: pick an option (with one more confirm - also on a card that has only a
`선택:` line and no decision bundle), press 「했어」 (done), comment (⌘/Ctrl+Enter), move a card between columns (drag on the kanban or
the detail menu; done is closed by the coordinator), change the assignee, and hand work to the coordinating session with 「새 카드」
(new card) in the header (admins can also pin · archive the project). Writes come only from a browser sign-in - requests that carry a
device token or the server token in the Authorization header are refused. If the card changed in the meantime nothing is written and
the screen redraws the current state; if its body was edited or it was closed, pick · done · move stay blocked until the detail is
read again. A write whose answer never arrived (dropped connection, timeout, 5xx) goes out as the same request when you press the same
button again, so it is not written twice (even across a server restart). A redraw keeps the field you were choosing and the comment you
were typing. A notification from an action on the board is rung into the receiving session by the ledger (see "Session doorbell"
above). The line "보낸 알림: 안 읽힘 a장 · 전달 대기 b장" (sent: a cards unread · b cards waiting - above the kanban in the all view, below the panels in my turn) and the card chips
(전달 대기 · 전달 불명 · 안 읽힘) are the receiving side of what you sent as a person - which device or session received it is not shown.

The server board has two schemes (dark · light). Pick one with the theme buttons in the account menu (시스템 system · 밝게 light ·
어둡게 dark); the choice stays in that browser (`fd-board-theme`). System (the default) follows the device setting, and an open board
switches as soon as the setting changes. Picking in one tab switches the browser's other open tabs too. The 「my turn」 amber is the
first thing the eye lands on in both schemes, text keeps 4.5:1 or more against every background it sits on in both (disabled buttons aside), and the my-turn,
running and blocked colors stay apart for red-green color blindness. Its font is
[Wanted Sans](https://github.com/wanteddev/wanted-sans) (SIL OFL 1.1), a variable woff2 subset cut to the 2,350 KS X 1001 Hangul
syllables, Latin and punctuation; it is embedded in the binary and served only by the same server at `GET /ui/font/<name>.woff2`
(no external CDN - the font is the same on a private network or offline, and opening the board leaves no trace on an outside
server). Characters outside the subset fall back to the system Korean font. The licence sits next to the font at
`server/internal/web/assets/board/font/OFL.txt`.

The header is one row: project · three page tabs (칸반 kanban · 표 table · 대시보드 dashboard) · 「카드 찾기」 (find cards) · 「새 카드」 (new
card) · 「운영」 (ops) · 「계정」 (account). The ops menu holds the timeline · progress · decision log · branches pages and project pin ·
archive (admins only); the account menu holds the viewer · theme · device approval · admin · log out. On an ops page the menu name shows that page,
as in 「운영 · 진행」. Above the kanban, table, timeline and dashboard a tool row has the 「보기」 (view) menu, named after the current tab
(view tabs · save view · manage tabs), and the 「거르기」 (filter) menu, with the number of active filters (label · branch · assignee · column
grouping · address filter chips). Only one menu is open at a time, and Esc or a click outside closes it. The refresh status shows in the
header as a red line only when a read fails or live updates are lost. At phone width the header takes two rows (project · new card · ops ·
account / the three tabs · find cards).

「진행」 (progress, `?page=progress`) in the ops menu shows who is doing what: at the top a one-line server health (API version · DB · disk)
and blocked · asks (open blocked · ask judgments - what a person should see first), then this project's coordinating session (the session that
receives notices of new work handed in - the first rung for each receiving account), people → sessions → the cards each session holds · the worker cards it dispatched (state · device · activity ·
age of each signal kind · branch · latest judgment - a worker that dispatched its own workers carries them underneath), every live claim
(outside the window too - with finish declarations that rolled back; the declarations also stay on the kanban card and the card detail, so
they survive a reclaim), the lane queues, judgment search (with the body to unfold) · rejection-reason distribution · snapshots. Every
panel carries its name and count in its head; an empty side panel (rejection reasons · unconfirmed results · snapshots · holds outside the
lane · sessions without a footprint) is not drawn, and one that could not be read is a single "could not read" line. Reclaiming a claim · releasing a lane row, and dropping an item from the card detail, take a
reason (4-2000 characters) and send the state you saw when you pressed the button (holding session · time, the row's session, the card's
state · claim) - if it changed in the meantime nothing happens and the screen redraws the current state. A write whose answer never
arrived stays in the header notice line, where 「결과 확인」 (check result) sends the same request with the same key again - it is not done
twice, even after a reload removed the row. A project named in the address that does not exist is not swapped for another one; the
screen says it cannot be found. The old address `/dashboard` forwards to this page.

「결정 기록」 (decision log, `?page=decisions`) in the ops menu lists the chosen project's decisions (`kind=decision` judgments), newest first, 30 at a
time. Filter by search text (fragments of title · body, all of them - closest first when present) · card id · author (an account, or
「계정 없음」 - no account) · period (two dates, end date included); the search reads by itself 0.3 s after typing stops, and the filters stay in
the address. 「거르기 지우기」 (clear filters) in the 「거르기」 menu clears only the four folded in the menu (card · author · from · to) - the
search text outside stays. Each row carries the kind · title · author · 「정정됨」 (corrected) for a
superseded decision · the linked cards (click to open the detail); the surface · judgment id · id of the superseding judgment sit under the
row's 「자세히」 (details), and the body unfolds (the same row as the progress page's judgments). 「이 카드의 결정 보기」 (this card's decisions) in the card detail opens the decisions screen filtered to that card. Filtering by a
card or account that does not exist says so instead of showing zero rows. Paging reaches the first 100,000 rows - past that, 「다음」 (next)
gives way to a hint to narrow the filters. When calling the data route (`GET /ui/decisions.json`) by hand, `from` · `to` are RFC 3339
instants (fractions down to microseconds), and the `+` of a time-zone offset must be sent as `%2B` (sent as is, it becomes a space and the
answer is 400 `bad_period`).

For a project with subprojects (`fd project sub`) the 「거르기」 (filter) menu gains a branch filter (all branches · project share · each subproject ·
each member, with open card counts) and a branch row: the one-line subproject staleness (the same words as `fd doctor`), shadowed
definitions · cards pinned to a deleted name, and each branch's coordinator session (the session that receives notices of new work
handed to that branch - for each receiving account, and where they escalate when there is none; branches that reach the same session
share one group). Card heads carry branch chips (pinned · spanning · pinned to a deleted name) and family chips
(`↑ parent`, `하위 1개 남음` - children left open, `후속 1개 열림` - follow-ups open on a closed parent, `하위 모두 닫힘` · `닫을 차례` -
ready to close, on an open parent whose children are all closed). 「열 안 묶기」 (group within columns) groups each column by branch or puts children under their parent
card (address `branch` · `group`). The card detail shows the branch · the family (with the child list - a card of another project opens
in that project) · where this card's notices go ("알림이 갈 칸" - the first rung for each receiving account), and 「부모로 묶기」 (bind under a parent) puts this card under another card of the same
project or detaches it (the same rules as `fd parent` - one level; a parent that is itself a child flattens to its root; the server says why
when it refuses). A card opened straight from the progress or decisions page reads its candidates on demand with [후보 읽기] (read
candidates). If someone changed the parent or the body in the meantime, it does not bind and reads again.

The coordinator session line (progress page · kanban branch heads) and "알림이 갈 칸" (card detail) have one line per receiving
account. The receiving accounts follow the same rule as notifications at write time: in the card detail, the account of the session
holding the card (otherwise the account that made it); on the progress page and the branch heads, every account that opened a
coordinator session in that subproject (otherwise the project) within 24 hours. Each account's first rung of the ladder (see
"Session doorbell" above) and that rung's sessions are shown separately - picking one across accounts would let one account's ① hide
another's ③. Three cases are kept apart: no receiving account (one line saying why - no notification is made), an account with no
live session on its devices ("전달 대기", waiting), and a failed read (one failure line). The candidates are only the live session
observations that account's devices handed in through fd agent.

The kanban's search · label · branch · assignee (all · me · none · each account) · my-turn filters run on the server - the kanban read
(`GET /ui/board.json`) takes filter keys (`branch` · `column` · `assignee` · `author` · `worker` · `machine` · `label` · `parent` · `from` ·
`to` · `q` · `turn`), and an unknown key is a 400. Put filter keys in the address (`?assignee=@me&label=bug`) and the kanban opens filtered.
Keys the filter controls do not have, or a key given more than once, show in the filter menu as "주소 거르기: key=value [끄기]" chips with a
[거르기 지우기] button, and a malformed value shows the server's refusal and [거르기 지우기] in place of the kanban (the filter menu opens by itself). Labels and machine names
match the ledger text as is (an `@ops` label can be picked too), tabs and newlines in the search turn into spaces, and one value is at
most 200 bytes. One search value matches when every word in it (split on spaces) is there - in any order, not necessarily adjacent,
case-insensitive - and several `q` in the address match when any one of them does. After a filter change, a late answer to the previous query is not drawn.
`GET /ui/query.json` returns the same filtered set without the kanban header, and the saved-view routes (`GET /ui/views.json` ·
`POST /ui/views` · `POST /ui/view-prefs` - shared and personal views, each person's tab order · hidden tabs) store views. Value shapes and
refusal codes are in DESIGN "서버 보드", "거르기 · 질의 · 저장된 보기".

「표」 (table, `?page=table`) in the header lists the same filtered cards one per row (the first cell is the same status slot as the board). 「열 고르기」 (choose columns) in the 「표 칸」 (table) menu turns columns on and off
(title · column · assignee · author · working user · device · branch · signal age · subproject branch · parent and children · predecessors ·
last judgment · updated at), clicking a column head sorts ascending → descending → off, and two group selects group up to two levels
(column · subproject branch · assignee · author · working user · device · parent · label). The subproject-branch column is a default only when the
project has branches (if the branch data could not be read the column stays, each cell 「미확인」 - unknown). Hovering a status cell shows the
card's actual column, and sorting by column keeps the same status text together within a column. The 「표 칸」 (table) menu summary carries
the count of active groupings and sort. 「없음」 (none) and 「미확인」 (unknown) are drawn apart (none is a blank cell for parent, predecessors and last judgment)
and always sort and group last. The parent cell, a parent group's head and the card detail carry a child progress bar
(the closed share - its text says what is left, `하위 N개 남음`); the predecessor cell shows what blocks this card (`← title · state`) and what this card blocks
(`→ title`); the last-judgment cell shows one line of the latest judgment. Cards of a project outside your read scope show only a coordinate
or a count, never a title. Clicking a row opens the card detail. On a phone-width screen the table folds into a card list. Columns, sort and
grouping stay in the address (`col` · `sort` · `group`).

「타임라인」 (timeline, `?page=timeline`) in the ops menu lays the same filtered cards' activity in a period on a time axis: the spans in
which a session held a card (bars - the right edge is dashed when the span was not closed by the window's end; in a live window that
means it is still held), judgments, what people did on the screen (고름 choose · 했어 done · 옮김 move · 댓글 comment) and landings that
finished ok (points). Rows are cards, sessions or people (switching rows does not read
again); the period runs from 6 hours to 90 days (7 days by default) and 「확대」 (zoom in) · 「축소」 (zoom out) · 「이전」 (earlier) ·
「다음」 (later) · 「지금」 (now) move it. Clicking a point opens that card's detail, scrolled to that judgment's full text and highlighted.
When nearby points overflow, 「+n」 opens the list of points at that spot. Rows and period stay in the address (`rows` · `span` · `end`);
when the address's period cannot be read (malformed, repeated or empty) the timeline gives way to the reason and 「기본 기간으로」 (back to
the default period). A past period with an explicit end is refreshed by polling only, not by change notices. Spans are folded from
the claim, finish, reclaim, leave and drop records. One page carries up to 2,000 bars and 2,000 points (20,000 point-card pairs); past
that the open bars and the latest are kept and the rest left out. The line above the timeline says only what was **not drawn** (how many
the caps left out · cards outside the read page · landings not tied to a filtered card), not how much was drawn - and when something was
left out or could not be read, a card without a row is "activity unknown", not idle. Periods of 7 days or more put the ticks on local midnights and label them with dates
only (a day's work sits under that date). The same read as JSON is
`GET /ui/timeline.json?project=<project>&span=7d` (the kanban's filter keys, period `span` and end `end`).

「대시보드」 (dashboard, `?page=dashboard`) in the header counts the same filtered cards as four tiles and charts. It never filters by
my turn - the numbers are always for the whole project (it takes filters such as label and assignee only). The tiles are a small picture,
a number and a name for open · running · human turn · blocked (open cards whose last judgment is blocked); clicking a tile opens the table view with that filter
(blocked opens the open cards sorted by latest judgment, and the dashboard lists the blocked cards itself). Tiles cannot be clicked
while a read is in flight (the previous picture is dimmed). The charts are the human-turn response time (from entering the human turn to
the first choose, done, comment or move to another column on that card by a person before the next entry; typical (p50) and slow (p90)
per entry day; turns still waiting in the human column and turns that ended without an answer are counted separately; with no answer in
the period the line 「아직 답한 것이 없다」 (no answers yet) and the entry · waiting counts replace the empty chart) · work finished per day (landings that finished
ok) · judgments per day by kind. The panel of machines with a stale signal and subproject drift counts right now appears only for stale,
warnings or unknown (not for "no signal" or "not yet" alone). On the dashboard the view menu's 「내 차례」 (my turn) button and the address's
turn chip are hidden. When days were counted in a time zone other than the browser's (UTC and so on) a chip by the period select says so. The period is 7 · 14
(default) · 30 · 90 days and days begin at the first instant of the day in the browser's time zone (after the jump on days without a
midnight). The numbers are counted on read. A chart that could not be read shows 「미확인」 (unknown) and a failure line, not zero. When done
cards exceed the read page (500), a line gives the count of cards outside it and says their activity was not counted. Hovering a chart
(tapping on a phone) shows that day's numbers, and 「표로 보기」 (as a table) shows the same numbers as a table (an open table stays open when
the same filter is read again). Change notifications re-read at most once every 30 seconds. The dashboard has no save-view buttons (save
filters from the kanban, the table or the timeline). The same read as JSON is
`GET /ui/stats.json?project=<project>&days=14&tz=America/New_York` (the kanban's filter keys, days `days` and time zone `tz`). Details are in
DESIGN "서버 보드", "대시보드".

The tab bar in the 「보기」 (view) menu above the kanban, the table, the timeline and the dashboard holds 「내 차례」 (my turn, the first tab) · 「전체」 (all) · saved views · 「보기 저장」 (save
view) · 「탭 관리」 (manage tabs). Save the current screen under a name as just for you or shared (everyone who sees the project); a tab
brings back its filters · page · columns · sort · grouping. Change something on a tab and 「바뀜」 (changed) appears with 「되돌리기」 (revert)
and 「이 보기에 저장」 (save into this view). 「이 보기에 저장」 overwrites only the settings you changed on this screen and keeps the rest
(settings this screen cannot draw). Only a filter the server has accepted is saved (not before its answer arrives, not
a refused filter). 「탭 관리」 sets each person's tab order and hidden tabs. If another tab or window changed the view you opened in the
meantime, 「그사이 바뀜」 (changed elsewhere) appears with 「새 판 열기」 (open the new version), and 「이 보기에 저장」 is refused instead of
overwriting. If the tab positions changed in the meantime, the screen reads the current values again and says so. A view saved from
the timeline holds only the filter and opens as a timeline (rows and period live only in the address, so zooming and moving do not
mark it 「바뀜」). Details are in DESIGN "서버 보드", "표 보기 · 보기 탭 줄" and "타임라인".

「갈래」 (branches, `?page=subprojects`) in the ops menu is where you view and edit the subproject definitions. The 「갈래 관리」 (manage
branches) link in the project table of the admin page (`/admin`) leads here too (`/projects/<project>/subprojects`). Each subproject shows
its scope · open card count (pinned count) · coordinator session · its own staleness; members and the project share show their open count and
coordinator session (the roster is the committed file, so it cannot be edited here). [서브 프로젝트 더하기] (add) · [범위 고치기] (edit the
scope - replaces the whole scope; the box starts with the current scope, one path per line) · [지우기] (remove) · [확인(ack)] all take a
reason and follow the same rules as `fd project sub set · rm · ack` (the server judges path validity · overlaps · shadowing and its refusal is
shown as is - paths and names are sent exactly as typed). Adding a name that already exists is not sent; the page points you to that row's
[범위 고치기] instead. When a staleness item carries a command, [제안대로 채우기] (fill as suggested) puts it into the box - a person still sends it.
The revision history shows, per revision, the scope before → after · who · where (web · CLI · session · machine) · the reason, and a revision
that changed a scope has [이 개정 앞으로 되돌리기] (revert to before this revision): it brings the scope back (a removal) or removes the name (a
creation). Its confirm box shows the current → reverted scope, the later revisions of the same name (their changes go too) and whether the
name was created again later. Nothing is overwritten - it is one new revision, and the reason starts with 「개정 N 되돌리기:」 (revert of
revision N). Every write carries the revision number the page was drawn from - if someone changed the definitions in the meantime, it does
not write and reads again. What you were typing is still there when you reopen the box, and if that scope changed in the meantime the box
shows the current scope next to your draft and asks you to pick [지금 범위로 다시 채우기] (refill with the current scope) or [내 초안을 개정
N 에 보내기] (send my draft against revision N) - until you pick, sending does not write. Any member can edit.

The card detail header and the bottom of each kanban card carry a quick-link row (previews · `링크:` links · commits). A `미리보기:` address
can open in a frame (iframe) inside the detail - **nothing opens by itself**: each row shows an 「바깥 내용 · host:port」 (outside content)
label with 「여기서 열기」 (open here) and 「새 탭에서 열기」 (open in a new tab), and no request goes to that address until you press one
(anyone who can write a card picks the address, so opening a card must not send requests to a server someone else chose or show a screen
that looks like the board). An opened frame sits under 「보드 화면이 아니다 - 여기에 보드 암호를 넣지 마라」 (this is not the board - do not
type the board password here). When the board is a cross-origin isolated document (COOP `same-origin` · COEP `require-corp` - a TLS board
or a board on a loopback address), **for the frame to load, the preview server must answer with `Cross-Origin-Embedder-Policy:
require-corp` (or `credentialless`) and `Cross-Origin-Resource-Policy: cross-origin`** - without them the frame stays blank (the browser
does not tell the page that it failed), while a new tab still works. A plaintext board without a certificate (`FD_TLS=plaintext-private`) is
not an isolated document: frames render without those headers, but a preview that uses threads (SharedArrayBuffer) does not run inside the
frame - open it in a new tab. An http preview inside an https board (other than loopback addresses) and a preview on the board's own origin
get only the new-tab link. Addresses that contain a user name · password are linked neither as a preview nor as a link.

**The screens live under a path no one can guess per install, `/fd-<port>-<tail>/`, and the sign-in cookie is sent only there.** Cookies do
not separate ports - neither `Domain` nor `SameSite` nor `__Host-` knows the port, and the browser splits cookies only by host and path. So
that a server on another port of the same host (say the board on `https://box:37430` and a preview on `https://box:5173`) does not receive the
board sign-in cookie, the server puts its screens under `https://box:37430/fd-37430-<tail>/` and binds the cookie to that path (baked without
`Path` by that path's sign-in form - behind a path-stripping proxy it is `/<prefix>/fd-<port>-<tail>/`). The tail is 32 random hex characters
the server stores in the ledger on first start, so restarts, restores from backup, and two servers on the same ledger all share the address.
The port alone does not give the name, so another server's page cannot call that path on purpose (fetch · redirect · frame) to collect the
cookie.

**The board address is told only to signed-in callers.** Opening the root, `/admin` or `/device` without a sign-in cookie shows a "board
address" notice (401) instead of a sign-in form, and it carries no tail. Ways to get the address:
- The 「보드」 (board) line of `fd whoami` (`fd login` points to that command when it finishes). For the first admin, `fd admin bootstrap`
  prints the board address too, and `fd admin recover` prints the tail.
- Opening an invite · password reset link (as shown on the admin screen) submits that screen's form into the board path, and you land on
  the board when done.
- Once this browser has opened the board, the board writes its address into browser storage (`localStorage` - per origin, so pages on
  other ports cannot read it) and the notice reads it and moves to the same screen inside the board. So the device approval address
  `fd login` shows (`<server>/device`) also just opens in a browser that has opened the board. In a fresh browser, open the board address
  from `fd whoami` and go to 「기기 승인」 (device approval) in its header.
- A browser already signed in (with a cookie from before the update) that opens an address outside the board gets a 303 to the same place
  inside the board. Attachment links (`/att/<sha256>`) too - downloads with a header (`Authorization: Bearer`) are answered in place.

The board document sends `Referrer-Policy: same-origin`, so the Referer of preview frames · new-tab links · images does not carry the
board address (preview frames and links also turn Referer off themselves), and no tail goes out in access logs · error text · `/healthz` ·
responses to callers who are not signed in. What remains:
- **A server on the same host cannot receive the cookie but can still plant a cookie of the same name in this browser.** In a signed-in
  browser the two cookies collide and you are told to sign in again (neither is picked; signing in again deletes the planted one - if that
  server set it with `Domain`, it cannot be deleted and this repeats); in a browser not signed in, the board may open as the account of
  whoever controls that server (check the account name at the top of the screen). The screen adds that note to same-host preview rows.
  Serve an untrusted preview server under a different host name (another machine name · another tailnet name).
- **People who know the board address** (the board's users · bookmarks · anyone who saw a screen share) can build a server on the same
  host that calls that path on purpose and collects the cookie. Treat the board address like a password.
- If a preview address's path is under the board's path (`https://box:5173/fd-37430-<tail>/…`), opening it sends the cookie - the screen
  offers that preview neither in a frame nor as a new-tab link and says why (change the preview server's path).
- Cookies baked before this version (`Path=/`) are re-baked onto the board path and the `Path=/` one deleted the first time the board is
  opened after the update (no new sign-in - but only sessions opened before the tail existed; a `Path=/` session opened after that is
  treated as planted and not moved). Until then, and in browsers that never open the board, the old cookie still goes to other ports.
- **Rolling back to an older version** has no such path, so you sign in once more at the root. Upgrading again afterwards makes the old
  version's cookie and the board-path cookie collide, so you sign in once more. Taking the ledger down to 33 and back up creates a new tail
  and changes the board address.
- If an https proxy does not pass `X-Forwarded-Proto` and receives on the default port, the port slot of the name becomes `80` (only the
  address looks so; cookies do not mix). Have the proxy pass `X-Forwarded-Proto`.

A board tab opened before the update keeps running outside the board with the old cookie. Submitting that tab's sign-in · invite · reset
form uses no credential and returns you to the same screen inside the board (the login code · link stay usable). Signing out in that tab
ends that session, deletes the old cookie, and - in a browser that remembers the board address - continues to the sign-out inside the
board. **Do not serve other apps under the
board's origin (scheme · host · port) by path** (one reverse proxy serving both `/fd/` and `/game/`) - such an app can send board writes as
same-origin requests, frame or no frame.

Commit links are built by the server from the project registration's remote address (`remote_url` - github.com · gitlab.com); a token · user
name in that address never reaches the screen. Without a remote address, for an unknown host, a path with percent-encoding, or a web page
address (`…/-/tree/main`), only the sha text shows. Nothing overflows sideways at phone width (390px). With `FD_LANG=en` on the server, the board's
header · menus · strip · drawer and ops pages are all English - what stays Korean is user text (card titles, judgments) and the text the
server writes into the data: the health line in the kanban branch header (「서브 프로젝트 낡음 N건 …」 - stale subprojects), the branch text in the
card drawer's branch section (「프로젝트 몫 - 경로 0」 · 「(사람이 고정)」), API error messages, an attachment's 「그림이 서버에 없다」 - image not
on the server, the 「소유자 선택」 - owner choice - note of a decision chosen on the screen, and the like. The board's short words (「표」 table,
「줄」 rows, 「시작」 from, 「갈래」 branch …) are translated only in the board page - the account screens, CLI, hooks and MCP never pick them up.

The board works from the keyboard alone: document order is Tab order (header → status strip → rows); the card drawer is a dialog, so focus
cycles inside it and Esc closes it (when a confirm line is up, the first Esc folds only that line) and returns focus to where it was opened. In a decision card's drawer the number keys (1-9) bring up that
option's confirm line (they do not write - ignored inside inputs and while composing Hangul). Menus are `<details>`, opened with Enter ·
Space and folded with Esc. There is no motion (no transitions or animations).

### Choosing in chat

Asking a person to choose in the conversation no longer drifts from the board. When a session asks with the question tool
(`AskUserQuestion`) or in chat in decision form (one choosing question line, then two or more numbered options, 「(추천)」 on exactly one),
the fd hooks open that question as a decision card and record on it the answer the person types in the conversation (「1」 · 「A로 해」 ·
「추천대로」). An uncertain answer is asked back with one line 「[fd 확인 #…] … 적을까요?」 and settled with 「예」 (or the board's
[이대로 확정]). The other way, an answer chosen on the board goes onto the next prompt of the conversation that asked, as one line
「[fd 보드 답 #d…]」, and the ask card closes when that line reaches the conversation - if it does not, the card gets a 「전달 미확인」
(delivery unconfirmed) chip. When the board and chat give different answers the one settled first stays and the mismatch is recorded
(the board's [정정] changes it). The session row of the progress screen shows the question that conversation is waiting on, chat answers
whose card could not be decided, and 「최근 소유자 지시」 (the start of prompts the person typed, 60 characters after masking).

- Sessions whose human-driven verdict (「Session doorbell」 above) is 「no」 (`-p` · SDK workers) are not taken in. A session whose verdict
  is unknown is taken in too, but opening cards and auto-settling plain-word answers happen only in 「yes」 sessions (the rest become
  candidates, settled through the confirm line). Unix only.
- The prompt's original text stays, masked, only in that device's local record; the ledger gets only a 60-character quote cut after masking
  secrets.
- It turns on only against a server that advertises the capability flags (`/healthz` `asks` · `act_binding` · `chat_answers` · `act_ask_hash` ·
  `deliveries` · `ask_tool` · `session_marks`) - mixed with an old server it behaves as before. On a shared-token deployment chat-answer writes
  are refused (403) and switch off for an hour at a time in that conversation (move to the accounts stage).
- The rules for the question shape, confirm lines and received lines are in [board/README.md](board/README.md) 「Asking a person to choose in
  chat」; the design is DESIGN 「채팅 답」 · 「보드 답 전달」.

## codex

```bash
fd setup --install-codex   # ~/.local/bin/fd-hook · ~/.local/bin/fd · ~/.codex/hooks.json
codex                      # open the TUI once and approve "Hooks need review"
```

- **Until approved, the hooks silently do not run.** Check with the codex section of `fd doctor`.
- codex's default sandbox cuts the network — `codex -c sandbox_workspace_write.network_access=true`.
- Put `~/.local/bin` on your PATH. codex has no MCP tools; use the `fd` command.

Why it is built this way, and the full table of what works, is in [Using it from codex](docs/codex.md).

## Configuration

The server reads environment variables through compose; sessions read `~/.flightdeck/config.json`
(written by `fd setup`) or environment variables. The Postgres ledger's variables (`FD_PG_*`, `FD_BACKUP_HOST`) go into the selection file `/etc/flightdeck/compose.env` (see "Postgres ledger" below).

| Variable | Side | Meaning |
|---|---|---|
| `FD_TOKEN` | server · session | The shared token. In the transition stage (`transition`) it works alongside device tokens; in the accounts stage (`accounts`) it only creates the first admin while there are none. Empty, with `FD_AUTH` other than `accounts`, a server listening beyond loopback refuses to start - only a loopback-bound server runs unauthenticated, and `/healthz` says so. On the session side the environment value wins over a stored device token |
| `FD_AUTH` | server | The auth stage. Empty or `transition` accepts the shared token together with device tokens and screen logins; `accounts` accepts only device tokens and screen logins. A ledger once started in `accounts` no longer starts with an empty value - the only way back is an explicit `transition` (see "Moving to the accounts stage" below) |
| `FD_TLS` | server | Transport. Empty is plain text (meant for loopback); with `files` the server listens with TLS itself using `FD_TLS_CERT` and `FD_TLS_KEY` (paths inside the container); with `proxy` a proxy in front terminates TLS and the server accepts only connections from `FD_TRUSTED_PROXY` (a CIDR list) and loopback. `plaintext-private` is plain text on a private network without a certificate: it starts only with `FD_AUTH=accounts` and takes only direct connections from private addresses, without forwarding headers, for an accepted Host ("Self-hosting without a certificate" below). Listening beyond loopback with an empty value refuses to start in `accounts`. An unknown value or a case variant is a start-up error |
| `FD_TLS_HOST` | server | Host directory holding the certificate and key for `FD_TLS=files`. Used only when the overlay `compose.tls.yaml` is added (append it to `COMPOSE_FILE` in the selection file) - it is mounted read-only at `/tls` in the container, and `FD_TLS_CERT` and `FD_TLS_KEY` are paths under it (`/tls/cert.pem` and so on). With the overlay added and this empty, `up` stops. A missing directory is not created (no empty folder gets mounted - creating the container stops). Give an absolute path **outside the server mounts** ("Moving to the accounts stage" step 1 below) |
| `FD_ALLOWED_HOSTS` | server | Host names accepted under `FD_TLS=plaintext-private` (a comma or space list, e.g. `nas.local`). Names only - an IP, a port or a name whose last label is all digits is a start-up error. Private IP literals and `localhost` are accepted without listing. In any other mode it is a start-up error. Do not list a public name |
| `FD_PUBLISH_ADDR` | server | The host address and port compose publishes the server port on (`<address>:<port>`, e.g. `127.0.0.1:7420`). Empty keeps today's 7420 on every interface. With `FD_TLS=proxy` bind it to loopback (step 1 of "Moving to the accounts stage" below). Write it in the selection file, not the shell - an empty shell value wins over the selection file and goes back to every interface |
| `FD_REPOS` | server | Where your repositories live (default `$HOME`). Everything derived comes from here — **keep it across upgrades** |
| `FD_REPOS2`–`FD_REPOS4` | server | Extra mounts when repositories live in several trees |
| `FD_UID` · `FD_GID` | server | Host user and group id (default 1000) |
| `FD_LEDGER_HOST` | server | Where the ledger backup goes (default `~/.flightdeck-ledger`). The backup is not written when the directory's `LEDGER` marker belongs to another ledger. Must be on a filesystem that supports hard links (same requirement as the attachment volume) |
| `FD_BACKUP_DIR` | server | Where `fd migrate` writes the dump it takes before upgrading a Postgres ledger (`--backup-dir` wins; when both are empty, `/backups` if it exists). The Postgres layer of compose sets it to `/backups` (on the host, `FD_BACKUP_HOST`). **Give each deployment its own directory**: a test system cloned by physical replication shares the ledger identity (cluster identifier and database name) with its source, so in a shared directory a rollback could pick the other deployment's dump |
| `FD_DUMP_TIMEOUT` | server | Deadline for one dump of a Postgres ledger (Go duration, default `30m`, at least 1s). The dump `fd migrate` takes before upgrading and the daily dump of `db-backup` use the same value: for both it is "this ledger's normal dump time plus headroom". Business writes wait while the pre-upgrade dump runs, so if the dump stalls (say the backup volume stops responding) this is the longest they stay blocked. Past the deadline pg_dump is stopped, the server drops the migrator's connection and its locks, and the version is not raised. The daily dump stops pg_dump past the deadline and counts the day as failed (a stalled dump holding table locks makes the DDL of `fd migrate` fail). Raise it if a large ledger's normal dump takes longer |
| `FD_BACKUP_HOST` | server | The dump directory of the Postgres layer. **No default**: if it is empty, `up` with the Postgres layer stops. The dump `fd migrate` takes before upgrading goes right in it, the daily dumps of `db-backup` into its `daily/<db>/` (newest 14 kept). Dumps hold the whole ledger, so **create it beforehand outside the server's mounts (`FD_REPOS`, the whole home by default, and `~/.flightdeck`)** (for example `/var/backups/flightdeck`, owner `FD_UID`, mode `0700`). **Give each deployment its own**: two deployments with the same database name sharing one directory would judge freshness by each other's dumps and rotate each other's dumps away. Setup is in "Running on Postgres" below |
| `FD_PG_INSTANCE` | server | The deployment name of the Postgres layer (default `flightdeck`). The names of the db container (`<name>-db`), both volumes (`<name>-pgdata`, `<name>-pgrun`) and the network (`<name>-net`) all come from it. **Write it only in the selection file**: if the shell gives it (even empty), the gate of `fdc`, of the start step of `fd setup` and of `fd-update` stops before calling compose, because shell values win over the selection file and a new shell without the value would pick another volume (an empty ledger). Production keeps the default; only rehearsals and tests write another value in that environment's selection file (the rehearsal in "Upgrade: SQLite ledger to Postgres" below) |
| `FD_PG_SERVER_PGPASS_HOST` · `FD_PG_BACKUP_PGPASS_HOST` | server | The pgpass files of the Postgres layer's two login accounts (server and daily dump). **No default**: if one is empty, `up` with the Postgres layer stops. Owner `FD_UID`, mode `0600`, line `db:5432:<db>:<account>:<password>`. They are the only place the passwords live (never in environment variables, command lines or URLs). **Keep them outside the server's mounts**: the server reads `FD_REPOS` (the whole home by default) (see "Running on Postgres" below) |
| `FD_PG_DATABASE` · `FD_PG_SERVER_USER` · `FD_PG_BACKUP_USER` | server | Database and login account names of the Postgres layer (default `flightdeck`, `fd_server` and `fd_backup`; lowercase letters, digits and `_` only). To change them, write them in the selection file: `FD_PG_DATABASE` decides which ledger it is, so like `FD_PG_INSTANCE` the gate stops if the shell gives it. `db-roles` creates and checks the accounts: the server account is a member of `fd_app`, the dump account of `pg_read_all_data`, and neither has privileged attributes. Each database gets its own dump directory (`daily/<db>/`), so after switching databases the new one neither counts nor deletes the old one's dumps |
| `FD_URL` | session | Server address (default `http://127.0.0.1:7420`; with `FD_ADDR` · `FD_TLS` in the same environment it targets that server) |
| `FD_INSECURE_HTTP` | session | The old escape hatch. `1` sends the token to any plain `http` address beyond loopback (no range check, through an environment proxy; by default it is refused before sending). The new path is plaintext consent per server address - `fd login` asks for that address ("Self-hosting without a certificate" below). `fd doctor` says when it is set |
| `FD_STATE_DIR` | session | Put the state files (outbox, caches, machine id) in one place. The receiver files of `fd agent` and the hooks (`sessions/` · `agent/`) live here too - the hooks and the agent need the same value for the doorbell to arrive (see "Session doorbell" above) |
| `FD_ATTACH_DIR` | server | Where attachment bytes live ("Attachments" below). compose gives `/data/attachments` (host `~/.flightdeck/attachments`). Empty turns attachments off - `fd serve` outside the container has no default place |
| `FD_ATTACH_QUOTA` · `FD_ATTACH_IMAGE_MAX` · `FD_ATTACH_VIDEO_MAX` · `FD_ATTACH_FILE_MAX` | server | Attachment limits: total server capacity (the sum of distinct bytes) · one image · one video · one file (default 20GiB · 20MiB · 200MiB · 10MiB; write `200MiB` · `1.5G` · a byte count). An unreadable value refuses to start. `FD_ATTACH_QUOTA=0` turns off new uploads only (viewing stays). Values changed on the admin screen ("첨부 상한" on `/admin`) are kept in `LIMITS` in the attachment place and win over these - "기동 환경값으로 되돌리기" (back to the startup values) deletes it. If that file cannot be read, new uploads are turned off and the screen shows why (saving again clears it) |
| `FD_ATTACH` · `FD_ATTACH_TIMEOUT` | session | `1` · `true` · `on` · `yes` uploads the image · video · file lines of write bodies and turns them into `att:` lines (off by default - `0` · `false` · `off` · `no` and unknown values are off too, "Uploading from this device" below) · the time limit for all uploads of one write (default `120s`) |
| `FD_LANG` | server · session | Output language. `en` for English (default Korean). The server side covers the account pages and the server board; the session side covers the CLI, hooks and MCP replies |

The traps behind each one are in [Running the server](docs/server.md).

**Session config file (format 2).** There are two files. `~/.flightdeck/config.json` keeps **the old format (`{url, token}`) as
it is**, holding the first server's address and the shared token - the file an old fd also reads and writes. The server
list (`servers[]`) and the repo bindings (`repos[]`) live next to it in `~/.flightdeck/servers.json` (0600) - an old version does
not know that file and never writes it, so while versions are mixed an old `fd setup` rewriting `config.json` does not drop the
bindings. The first server's address is always the `url` in `config.json` (when an old `fd setup --url` changes it, the new
version sees that address too). Each server's device token lives in `~/.flightdeck/tokens/<server name>` (0600) together with the
address it was issued for. A request carries a stored token only when its scheme, host, port and base path all match that address - the
device token file first, else the shared token in `config.json` - and a request carrying a token does not follow a redirect outside
that base path. So pointing `FD_URL` at another address (including another base path on the same host) leaves the stored token behind;
to send a token there, give `FD_TOKEN` too. An old-version token file with no base path is pinned once to the base path of the server
address at the moment the new version first reads the configuration, and rewritten (if the scheme, host or port differ it is not pinned
and not sent) - **before upgrading, do not leave an address changed by an old `fd setup --url` to another base path on the same host.**
If it changed before the new version first read it, the token is pinned to the changed path; then delete that token file, run
`fd login` to the right address again, and revoke the old device on the admin screen (`/admin`). A machine with only the old format (no `servers.json`) is **read in place, never
converted** — the new version reads `config.json` as a single server `default` with that token. The shared token changes only
through `fd setup --token` or `--clear-token` (and `--url` to another origin or base path); `fd logout` deletes only the device token file. Every config write
re-reads and rewrites under the same file lock. A repo bound to a server missing from the config (a broken binding) is refused
instead of falling back to the first server (`FD_URL` sends it to that address). The same holds when `servers.json` exists and either
file cannot be read - requests are not sent to the first server in `config.json` without knowing the bindings, and `fd doctor` says which
file broke and why (`fd login`, `fd logout` and `fd setup`, which rewrite the config, stop before asking the server too). `fd login` writes the
new device token to its token file **before** the config - the server has already replaced the old token at that moment, so if the config
write fails the new token stays, and logging in again after fixing the cause takes over the same device row.

```bash
fd login https://fd.example.internal:7420   # enter the code shown in the browser to get a device token (--name names the server)
read -rs L; printf '%s\n' "$L" | fd login --invite -; unset L   # paste the invite link and press Enter (not echoed) - sign up and log in
fd whoami                                    # which server requests go to, and the account and device it sees
fd project register                          # register this repo on the first server (or --server); bind it here once the server accepts (--as for another key)
fd project register --suggest                # list worktrees where this device's sessions opened that still exist (registers nothing)
fd project unregister                        # drop only this device's binding (the server's project stays)
fd server ls                                 # server entries (the first is the default for unbound repos) · add <name> <url> · rm <name>
fd logout                                    # revoke this device on the server and delete the token file
```

When the server refuses a session open as unregistered (409 `project_unregistered`), this device leaves a mark for that repository,
and from then on its hooks, MCP and CLI send nothing to any server - `SessionStart` only says 「이 저장소는 fd 에 등록되지 않았다.
`fd project register` 로 등록하면 보드에 보인다」 (this repository is not registered with fd; register it with `fd project register` to
show it on the board). Registering clears the mark. Owner-device sessions that the server's auto-registration (`FD_AUTO_REGISTER`, on by
default) accepts keep working as before.

The device id is this machine's machine-id, so sessions this machine opened before logging in carry on afterwards. `fd login` and
`fd logout` pass the same gate as `fd setup --token`: they do not switch while outbox entries queued under the current credential
remain (`--hold-outbox`).

**Signing up and logging in with an invite link.** Given an invite link (`https://<server>/invite/<token>`), feed it to
`fd login --invite -` on standard input. The server address comes from the link (including the path prefix of a deployment behind
one; giving a server address argument as well is refused). Once fd shows the device code bound to that invite, open the same link in
a browser, sign up, and under 「함께 승인할 기기」 (devices to approve with it) on the sign-up page pick the device with the code shown in
the terminal - only that one is approved, and the rest is the same as `fd login`. If you signed up from another device or address, enter the code at
the board's 「기기 승인」 (device approval, `<board address>device`). The invite link is itself a secret until it is used, so do not pass it as a command-line argument - it would stay in
the shell history and in the process arguments other users on the machine can read (`--invite <link>` is accepted but not
recommended). A terminal on standard input is refused before reading, since the typed link would be echoed (the same check as
`fd setup --token -`). fd never prints the link or the token again on screen, in errors or in logs, and does not follow a redirect to
another origin. If this machine already holds a device token for that server it keeps using that device row, but only when the link's
server matches the stored server down to the base path - another path on the same host counts as another server and gets no token
(it comes in as a new device). When it does carry that token, the requests go to the stored server address rather than the link
(only the invite token is taken from the link), and a redirect outside that base path is not followed. An older server that does not
know invite logins is reported and fd stops - open the link in a browser, sign up, then
run `fd login <server>`.

**Account pages (web).** On a server with accounts, people do the following in a browser. The board header links to
「기기 승인」 (approve a device) and, for admins, 「관리」 (admin).

- `/login` - sign in with a login name and password, or with a login code (issued by bootstrap or `fd admin recover`).
- `/invite/<token>` - the invited person picks a login name, display name and password, signs up and is signed in on the spot (the
  link lasts 7 days and works once).
- `/reset/<token>` - set a new password (the link lasts 24 hours and works once). Every other web sign-in of that account ends, and
  **so do all of its device tokens** - fd on those devices gets a 401 saying the token was revoked. Run `fd login <server address>` again
  on each device you keep using (a device request that was approved but has not received its token yet is dropped too, so redo that
  `fd login` as well). The page says this, with the number of live device tokens, before you submit.
- `/device` - approve a device by typing the code `fd login` showed in the terminal. Before approving it shows the requesting device
  name, address and time, and which device the token will attach to (a new device, or replacing an existing one).
- `/admin` - opens only for an admin's web sign-in (not with an admin's device token). Issue and revoke invite links; change an
  account's role, disable it or issue a password reset link; revoke devices; remove a project (count first, then confirm). Server
  settings are read-only (the attachment limits, whether attachments are running and attachment usage show here too).

**Removing and archiving projects happens only from an admin's web sign-in, in every auth mode.** With an admin account's device
token (the value `fd login` issues and hooks, MCP and `fd` commands use), `fd project rm` (counting too) is refused with 403
`admin_browser_only`. In transition mode (`FD_AUTH` empty or `transition`) the shared token (`FD_TOKEN`) and no-auth are refused too,
as a header or as a sign-in cookie, with 403 `admin_account_required`. Either way `fd` points at "remove project" on the admin screen
(`/admin`), and pinning and archiving from the board header also take an admin's web sign-in. A transition-mode server accepts web
sign-in as well, so on a server with no accounts yet:

1. Create the first admin on the server host (works only while there are no admins). In a container:
   `docker exec flightdeck fd admin bootstrap --login <name>`; for `fd serve` outside a container:
   `FD_URL=http://127.0.0.1:7420 FD_TOKEN="$(cat ~/.flightdeck/token)" fd admin bootstrap --login <name>`. A no-auth server started
   without `FD_TOKEN` cannot call bootstrap, so restart it with `FD_TOKEN` first. If an admin already exists,
   `fd admin recover <login>` inside the server container issues a new sign-in code.
2. Enter the sign-in code (single use, one hour) at `<server address>/login` in a browser.
3. On `/admin`, use "remove project": count first, then confirm.

An issued invite or reset link is shown **once** on the result page. Copy it and hand it to the recipient yourself (the server does
not send mail yet). If the admin opens that link and submits it, the link is used up, so only copy it. Demoting or disabling an admin
also ends the unused invite and reset links that admin issued. Sign-in, sign-up, setting a password and entering a device code are
rate limited - 10 a minute per address and per account (or link), with a server-wide cap as well. If you hit it, try again in about
a minute.

`FD_LANG=en` translates **at the output boundary**: the board (`fd status`), add · next · pick · note ·
finish · show, land, the tail and Stop prescriptions are covered first. A line the table
(`server/internal/lang/catalog.go`) does not cover stays in Korean as a whole — no half-translated
lines. The server board translates both its document text and its script text. The account pages (sign-in, sign-up, setting a
password, device approval, results, admin, project removal, board address notice) translate their page text and the fixed sentences the
server puts on them (results, notices, the settings table); a refusal reason from the ledger stays a Korean line. `fd doctor` and rarer
diagnostics are still Korean.

## Moving to the accounts stage

A server in the transition stage (`FD_AUTH` empty or `transition`) accepts the shared token (`FD_TOKEN`) alongside device tokens and
screen logins. The accounts stage (`accounts`) accepts only device tokens and screen logins; `FD_TOKEN` is then used only to create the
first admin while there are none. The order is **confirm that every device connects with a device token, narrow, rotate the shared
token, and only then invite a second person**. Done the other way round, entries that a session you did not reopen wrote with the
shared token stay in its outbox with 401. None of the commands below put a token value on the screen or on a command line.

**Prerequisites - two versions.** Steps 1-5 need the server and the plugin on every device at 0.62 or later (`/fd-update`, and update
the plugin on each device): signup, device approval, the admin screen and `fd login` arrive in that version. **From the narrowing of step
6 on, the server must be the version that carries this section.** The start-up judgment that keeps a narrowed ledger from starting
without `FD_AUTH` (the ledger's auth-mode marker) arrives there: a 0.62 server also starts with `FD_AUTH=accounts` and its `/healthz`
says `"auth_mode":"accounts"`, but it writes no marker, so a later start without `FD_AUTH` quietly reopens the transition stage. The
check line before step 6 measures the running server. The `requests by principal` line of `fd doctor` and the refusal of
`fd setup --token*` over a device token arrive in that version too: with an older server that line of `fd doctor` says
`not reported by the server (older build)`. The server's `/healthz` says `"auth_mode":"transition"`. `fdc` and `fdwhere` below are the shell
functions of step 5 of the preparation in "Running on Postgres" (they work as they are for a container on a SQLite ledger too). The
selection file is `/etc/flightdeck/compose.env`: on a SQLite ledger without one, create the first directory of preparation step 2
(`/etc/flightdeck`) and write a new file in it. A SQLite ledger's selection file has no overlay line (`COMPOSE_FILE`): `fd-update` and
the upgrade tell a Postgres ledger by that line (the file merely existing is not enough), and if you later move to Postgres, preparation
step 4 carries this file's lines into the switched-off file. If only the switched-off file (`.off`) exists you are in the middle of an
upgrade; finish that first. Every `fdwhere` in this section runs inside a subshell `( … )`: `fdwhere` reads the running server's shared
token into the shell, and `fd whoami` or a session started from a shell that kept it goes with the shared token instead of the device
token.

**1. Transport and address (container).** By default the container publishes on every interface (`:7420`), so in plain text it does not start in
`accounts` (start-up stops with the reason). Where a reverse proxy in front terminates TLS, open it with `FD_TLS=proxy`. First make every
device (the server host included) connect through the proxy's `https` address: `proxy` requires on every request outside the health
check an `X-Forwarded-Proto: https` that the proxy overwrote, so even the server host's sessions get 403 `transport_refused` on the
plain loopback address. Move a device that does not use that address together with its shared token (changing only the address leaves
the shared slot behind at the old one). Replace the example address with the proxy's:

```bash
read -rs T; printf '%s\n' "$T" | fd setup --url https://fd.example.internal:7420 --token -; unset T
```

`proxy` only holds **once the direct path is closed**. The container may see the host's proxy and a device that connects straight to
`:7420` as the same gateway address - while the direct path is open, a plain request gets through the transport gate with one
`X-Forwarded-Proto: https` line (that request's token or cookie already crossed the network in plain text) and dodges the requester
share of the attempt limits with `X-Forwarded-For`. So the order is: here in step 1, point the proxy's target at loopback and bind the
publish to the host's loopback, closing the direct path → step 2 (the owner account) → measure the trusted address → turn `proxy` on,
restart and check → step 3. The second way of measuring the trusted address uses a screen login, so turning `proxy` on comes after
step 2.

First set up the proxy. Change the proxy's target (the server address the proxy connects to) to `127.0.0.1:7420` - the same loopback
address and port as the `FD_PUBLISH_ADDR` you will write into the selection file below. Then check that the proxy drops the
`X-Forwarded-For` coming in from devices and overwrites it with the real connecting address - if it passes it along, a requester
address made up by a device still reaches the server even with the direct path closed. **If you do not know that it overwrites,
stop** - check the proxy's configuration first.

On the server host, measure the current publish:

```bash
( set -eu
  pa=$(docker port flightdeck 7420/tcp)
  printf 'publish: %s\n' "$pa"
  if printf '%s\n' "$pa" | grep -Evq '^(127\.0\.0\.1|\[::1\]):'; then echo '1: the publish is open beyond loopback - before binding, go on to the direct control below. After restarting with the bind, stop: remove FD_PUBLISH_ADDR from the shell (an empty value too), fix the line in the selection file and restart' >&2; exit 1; fi
  echo '1: the publish is loopback only'
)
```

If it says `1: the publish is loopback only`, the direct path is already closed in this deployment - skip the control below. Do not
reopen the port to run it. If the publish is open beyond loopback, check the direct path as a control before the change. Run the
direct check on a device other than the server host. Set `h` to the server host's own name or address (not the proxy address), e.g.
`h=fd-host.example.internal`. No token is sent, and it does not go through the environment's proxy or `~/.curlrc`:

```bash
( set -u
  : "${h:?set h to the name or address of the server host itself}"
  c=$(curl -q --noproxy '*' -s -o /dev/null -w '%{http_code}' --max-time 5 -H 'X-Forwarded-Proto: https' "http://$h:7420/api/v1/whoami"); e=$?
  echo "direct: curl $e · HTTP $c"
  if [ "$e" = 7 ]; then echo 'the direct path is closed (connection refused)'
  elif [ "$e" = 0 ] && [ "$c" = 403 ]; then echo 'the direct path is closed (403 - it reached the server, but the transport gate refused it as outside the trusted address)'
  elif [ "$e" = 0 ] && [ "$c" = 401 ]; then echo 'a direct plain request got through the transport gate (401) - right as the control before binding, stop after binding' >&2; exit 1
  elif [ "$e" = 28 ]; then echo 'timed out (curl 28) - cannot tell a block from a slow network: judge by the publish check (docker port) on the server host - stop' >&2; exit 1
  else echo 'could not measure the direct path - stop' >&2; exit 1; fi
)
```

**Run it once before the change** - it should then stop with `HTTP 401` (the control: that address reaches the server directly). If
it is not 401, `h` is not the server host - fix it and measure again.

Then, while writes are paused, write one line into the selection file: `FD_PUBLISH_ADDR=127.0.0.1:7420` (the same loopback address
and port as the proxy's target). Do not put `FD_PUBLISH_ADDR` in the shell - compose reads the shell value before the selection file,
and an empty value falls back to the default (every interface), silently undoing the loopback bind (`fdc` and `/fd-update` stop when
the shell has it, even empty). Then restart - this block measures the publish address (`host_ip`) of the rendered configuration
before starting, and does not start unless it is loopback:

```bash
(
  fdwhere || exit 1
  cd "$w" || exit 1
  hi=$(fdc -p "$p" config | sed -n 's/^ *host_ip: *//p')
  printf 'rendered publish address: %s\n' "${hi:-(none - every interface)}"
  case "$hi" in 127.0.0.1|::1) ;; *) echo '1: stop - the rendered publish is not loopback: fix the FD_PUBLISH_ADDR line in the selection file, remove the shell value (an empty one too) and run it again' >&2; exit 1 ;; esac
  fdc -p "$p" up -d --build
)
```

After it is up, run the publish check above again and look for `1: the publish is loopback only`, then run the direct check above
again from another device and look for `the direct path is closed`. **On 401, stop** - a direct plain request got through the gate
(the publish is open beyond loopback).

For the server to listen with TLS itself use `FD_TLS=files`. `FD_TLS_CERT` and `FD_TLS_KEY` are paths inside the container, so the
certificate directory is mounted by the overlay `compose.tls.yaml` - make a directory holding only the certificate and the key **outside
the server mounts** (owner `FD_UID`, directory `0700`, key `0600`) and write it in the selection file that is on (`.off` if it is off).
Do not pass it from the shell - `/fd-update` must render with the same selection file so its before-stop comparison sees the same mount.
Change the overlay line by appending `:compose.tls.yaml` (do not add a second line) and write the four below:

```
COMPOSE_FILE=compose.yaml:compose.postgres.yaml:compose.tls.yaml
FD_TLS=files
FD_TLS_HOST=/etc/flightdeck/tls
FD_TLS_CERT=/tls/cert.pem
FD_TLS_KEY=/tls/key.pem
```

- The container side is fixed at `/tls`. It is not mounted at the same path like the repository mounts because `fdrepos` and
  `/fd-update` read every "source = destination" mount as a repository slot.
- A missing directory is not created: creating the container stops with `bind source path does not exist`. **macOS** (Docker Desktop,
  OrbStack) shares only some Mac locations with the VM - a location that is not shared (such as `/etc` under OrbStack) is read on the VM
  side and stops for the same reason or mounts something else. On a Mac put it under the shared `/Users`, narrow `FD_REPOS` (default:
  the whole home) to your repository trees and keep the directory outside them (e.g. `~/.flightdeck-tls`).
- The server reads the files once at start - restart it after renewing the certificate. A symbolic link pointing outside this directory
  breaks inside the container (certbot's `live/` points at `../../archive`) - copy the files themselves.

After restarting with `files` the plain address no longer answers, so drain each device's outbox first (`fd status` and
`fd doctor` of step 5) and move the addresses after the restart. Where the direct path cannot be closed for sure (the proxy runs on
another host, so the publish cannot be bound to loopback), `files` is the safer choice. A server started outside a container with
`fd serve --addr 127.0.0.1:7420` is plain loopback and skips this step. To use it only on a private network without a certificate, skip
this step 1 and in step 6 write `FD_TLS=plaintext-private` together with `FD_AUTH=accounts` (it cannot start with the transition stage -
see "Self-hosting without a certificate" below).

**2. The owner account.** A ledger brought up from an older version already has the admin `owner` (no password). On the server host,
issue a login code once:

```bash
docker exec flightdeck fd admin recover owner
```

On a fresh empty ledger, `fd admin bootstrap --login <name>` on the server host creates the first admin and issues the code (it uses
this machine's shared token and works only while there are no admins). Either way, enter that code (once, one hour) on the sign-in screen of
the board address printed with it (`<server address>/fd-<port>-<tail>/` - with the port the browser opens), then on the board's `admin` issue a password reset link for your own account, open it and set a password.

**After step 2 - turning `proxy` on (when step 1 chose the proxy deployment).** The trusted address (`FD_TRUSTED_PROXY`) is **the
one address you measured**, not a range (`/32` for IPv4, `/128` for IPv6). Measure it two ways and compare. Measure both **before**
turning `FD_TLS` on - once it is on, the approval screen shows the device address the proxy passed along.

- On the server host, the gateway of the container's network:

  ```bash
  (g=$(docker inspect flightdeck -f '{{range .NetworkSettings.Networks}}{{println .Gateway}}{{end}}') && printf 'gateway: %s\n' "$g")
  ```

- On the server host, start `fd login <proxy address>` and enter the code from the terminal at `<proxy address>/device` in a browser.
  The request address on the screen before approving is the proxy's address as the server saw it. **Do not approve** - cut the
  terminal with Ctrl-C (the code expires on its own; the device token comes in step 3).

If the two match, that is the address. If they differ, the approval screen's value is the address the server actually saw - use
that one alone and do not widen to a range that covers both.
The container network's gateway belongs to the network (`flightdeck-net`, "Running on Postgres" setup step 1), so it stays the
same across updates and restarts. Removing and recreating the network changes it, so measure again then. Builds from before that
network joined the version directory's default network, so every update changed the gateway - when the running server trusts its
own network gateway as a single-address entry (`/32`, `/128`), `/fd-update` checks the next start's network gateway against the
next start's trusted address before taking anything down, and if it is outside, does not take it down and prints the fix (replace
only the old gateway entry in the list). Rolling back to a build from before that network, that build's comparison does not check
this - measure that build's default network gateway and fix that entry in the selection file **before** starting it ("Going back
to the old plugin version" under "Rolling back after the move").

Then, while writes are paused, add two lines to the selection file: `FD_TLS=proxy` and `FD_TRUSTED_PROXY=<measured address>/32`
(`/128` for IPv6). Restart with the start block of step 1 (it does not start unless the rendered publish is loopback) and look for
`1: the publish is loopback only` from the publish check. If `fd whoami` on each device still answers, the trusted address is right -
a 403 `transport_refused` means the trusted address or the proxy's header overwrite needs fixing. Then run the direct check again from
another device and look for `the direct path is closed`. **On 401, stop** - a direct plain request got through the gate (the publish
is open beyond loopback, or the trusted address also covers direct connections). Then go on to step 3.

**3. A device token on each device (the server host included).** **First remove `FD_TOKEN` from the client environment.** If your
shell profile or the env of the Claude Code settings carries `FD_TOKEN`, take it out and open a new terminal (also close a shell where
`fdwhere` ran outside a subshell: it reads the running server's shared token into that shell). The environment wins over the stored
device token, so if it stays, everything started from that environment goes with the shared token, starting with the `fd whoami` below
(the `토큰` (token) line of `fd whoami` says where it read it; `fd setup` warns too). In that new terminal:

```bash
fd login
fd whoami
```

Type the code shown in the terminal at `<server address>/device` in the browser. When `fd whoami` says `주체 device · 계정 <name>` (principal
device, account) and its `토큰` line is not `FD_TOKEN 환경변수` (the FD_TOKEN environment variable), the token is in place (these
diagnostic lines are Korean in every language setting). Then, in this order:

- **Close and reopen every Claude Code window on that device.** An MCP server reads its credential when it starts: the MCP of a window
  left open keeps writing with the shared token until the window closes.
- **Check from inside a reopened window.** Run `fd whoami` in that session's shell and see that the server, account and device are the
  ones you expect (the session's shell and its MCP inherit the same environment). The `인증` (auth) line of `fd setup` says
  `기기 토큰 · 계정 …` (device token, account).
- Once a device holds a device token, do not put the shared token back with `fd setup --token*`. This version refuses; earlier versions
  overwrite the device token.

**4. The board.** Nothing to do - the board is the server board alone, read and written through a browser sign-in (an account).
The local board each device ran on its own before 0.104 was retired (what to clear is under "Kanban board" above). Take it down first
on a device where it still runs - an old board reading with the shared token shows up in the count of step 5 and only gets 401 after
step 6.

**5. Before the swap.** Pause writes: start no new work and let running sessions finish theirs. Then, on each device:

```bash
fd status
fd doctor
```

`fd status` replays the outbox with the current credential, and `outbox pending` of `fd doctor` (`아웃박스 대기` in Korean output) must be 0. If something is
pending, read the lines below it: a positive count is not all shared-token entries. A line saying `다른 자격증명(서버 · 토큰)으로 쌓여 자동 재생하지 않는다`
(queued under another credential, server and token, so not replayed automatically) means a window you did not reopen (shared token) queued them. While the
old credential still works, replay them once with the shared token on that device (paste the value and press Enter; it does not show):

```bash
(printf 'FD_TOKEN: ' >&2; read -rs FD_TOKEN; echo >&2; export FD_TOKEN; fd status >/dev/null; fd doctor)
```

Entries of the same binding share their idempotency keys, so sending them twice still records one. Drain any other pending entries
(server unreachable, recovery wait) as `fd doctor` prescribes. As a server-side aid, read the `requests by principal` line of `fd doctor` on one device
twice, a few minutes apart. `shared` and `anonymous` must not grow (the counts accumulate since the server started, and
each `fd doctor` counts once itself). If they grow, something still arrives with the shared token (a window not reopened, an `FD_TOKEN`
in the environment, an old board, a script). **A count of 0 does not prove that no idle old MCP is left**: it may simply not have called
in the meantime. That is why reopening the windows in step 3 is the procedure and this count only an aid.

**6. Narrow.** First measure that the running server is a version that knows the start-up judgment of a narrowed ledger (the marker;
see the prerequisites). The marker shipped in the same version as `requests by principal`: a server that does not report those counts
(`not reported by the server (older build)`) does not know the marker either, and an unread count leaves the version unknown. On this
device:

```bash
fd doctor | grep -Eq '(주체별 요청 수|requests by principal)  [a-z_]+ [0-9]' && echo 'go on to step 6' || echo 'stop - the running server is a version without the marker, or the counts could not be read: bring the server up to date with /fd-update and start again from step 5'
```

Go on only after `go on to step 6`. Put the line `FD_AUTH=accounts` in the selection file (if there is already an `FD_AUTH=` line, change
that line). Then restart; when the selection file has an `FD_AUTH=` line, `fdwhere` does not put the running server's value into the
shell, so the selection file decides (the up line of `/fd-update` makes the same judgment):

```bash
(fdwhere && cd "$w" && fdc -p "$p" up -d --build)
```

For `fd serve` outside a container, add `FD_AUTH=accounts` to the start command. When the `/healthz` of the server address says
`"auth_mode":"accounts"`, it is narrowed. This start leaves a "raised to the accounts stage" marker in the ledger. From then on the ledger
does not start without `FD_AUTH` (an empty value included): start-up stops with the reason (the container restarts over and over and
`docker logs flightdeck` shows the reason). That keeps paths that do not pass `FD_AUTH` (a new shell, the start hint of `fd setup`, a
hand-run compose up) from quietly reopening the transition stage, where the shared token works again. The only way back is an explicit
`FD_AUTH=transition` (see "Rolling back" below). An older image that does not know the marker ignores it: when you roll the version
back, pass `FD_AUTH=accounts` with it.

After narrowing, measure again on each device: `fd whoami` still says `주체 device`, and the outbox of `fd doctor` after
`fd status` is 0. **If it is not 0, do not go on to step 7.** Those are entries that a session you did not reopen queued during the restart: they only wait with 401, they are neither lost
nor quarantined. Roll back explicitly ("Rolling back"), send them once with the shared-token replay of step 5, reopen that window and
do step 6 again.

**7. Rotate the shared token.** Keep the old value in a file next to it (`token.old`) until the checks of step 8 are done. Pass the new
value only to the server's start command: with `unset FD_TOKEN`, `fdc` reads the server token file. The block is a subshell under
`set -eu`, so if the new value cannot be made it stops without restarting - an empty (whitespace only too) value or one equal to
the old value also stops it before the restart. After the restart it compares the running server's
`FD_TOKEN` with the new token file by fingerprint (sha256), never printing the value. If `token.old` already exists it carries on with
the earlier rotation (it does not make yet another value):

```bash
( set -eu
  d=$HOME/.flightdeck; umask 077
  fp() { printf '%s' "$1" | openssl dgst -sha256; }
  if [ -e "$d/token.old" ]; then echo "7: carrying on with the earlier rotation ($d/token.old exists - it goes only after step 8)"; else cp "$d/token" "$d/token.old"; fi
  if [ "$(fp "$(cat "$d/token")")" = "$(fp "$(cat "$d/token.old")")" ]; then
    openssl rand -hex 32 > "$d/token.new"; [ -s "$d/token.new" ]; mv "$d/token.new" "$d/token"
  fi
  if [ -z "$(tr -d '[:space:]' < "$d/token")" ] || [ "$(fp "$(cat "$d/token")")" = "$(fp "$(cat "$d/token.old")")" ]; then echo '7: the new token is empty or equals the old one (no new value was made) - not restarting' >&2; exit 1; fi
  fdwhere || exit 1
  unset FD_TOKEN
  cd "$w"; fdc -p "$p" up -d --build
  run=$(docker inspect flightdeck -f '{{range .Config.Env}}{{println .}}{{end}}')
  run=$(printf '%s\n' "$run" | sed -n 's/^FD_TOKEN=//p')
  if [ "$(fp "$run")" != "$(fp "$(cat "$d/token")")" ]; then echo '7: the running server FD_TOKEN is not the value of the new token file - do not go on to step 8' >&2; exit 1; fi
  echo '7 done: the running server came up with the new shared token (the fingerprints match)'
)
```

For `fd serve` outside a container, restart it with `FD_AUTH=accounts FD_TOKEN="$(cat ~/.flightdeck/token)"`. The old value left in the
shared slot of each device's `config.json` no longer works anywhere (no need to delete it: the devices go with their device tokens).

**8. After the swap.** In a new shell (open a new terminal), see that a restart driven by the selection file alone still comes up in
`accounts`. If the line is missing the server refuses to start; neither way opens the transition stage. The shell's `FD_AUTH` is
cleared (even if `fdwhere` carried it) so only the selection file is left:

```bash
(fdwhere && unset FD_TOKEN FD_AUTH && cd "$w" && fdc -p "$p" up -d --build --force-recreate --no-deps flightdeck)
```

Then, on the server host, try four credentials against a protected API of **the same server**. First set `u` to the server address
and `o` to the owner account's name (`owner` from step 2, or the name made with `--login`) (for example
`u=https://fd.example.internal:7420 o=owner`; if the system does not trust the certificate of `files`, add `--cacert <certificate>`
to the curl in the block). The response bodies are discarded and only the status numbers are printed. The block deletes `token.old`
only when the old shared token, the new shared token and no token are all 401, `fd whoami` of this device at the same address
(`FD_URL="$u"`) says `주체 device · 계정 <o>` (the owner's device, 200), and the fingerprints measured again right before the delete
say old value ≠ new value = the value the running server takes; if anything else, it stops without deleting:

```bash
( set -eu
  : "${u:?set u to the server address}" "${o:?set o to the owner account name}"
  d=$HOME/.flightdeck
  fp() { printf '%s' "$1" | openssl dgst -sha256; }
  unset FD_TOKEN
  st() { curl -s -o /dev/null -w '%{http_code}' -K - "$u/api/v1/whoami"; }
  old=$(printf 'header = "Authorization: Bearer %s"\n' "$(cat "$d/token.old")" | st)
  new=$(printf 'header = "Authorization: Bearer %s"\n' "$(cat "$d/token")" | st)
  none=$(: | st)
  echo "old-shared $old · new-shared $new · no-token $none"
  if [ "$old" != 401 ] || [ "$new" != 401 ] || [ "$none" != 401 ]; then echo '8: not all three are 401 - token.old stays' >&2; exit 1; fi
  me=$(FD_URL="$u" fd whoami)
  who=$(printf '%s\n' "$me" | grep '^주체 ' || :)
  case "$who" in "주체 device · 계정 $o"|"주체 device · 계정 $o "*) ;; *) echo "8: this device does not read as a device of the owner account ($o) at the same address - token.old stays" >&2; exit 1 ;; esac
  run=$(docker inspect flightdeck -f '{{range .Config.Env}}{{println .}}{{end}}')
  run=$(printf '%s\n' "$run" | sed -n 's/^FD_TOKEN=//p')
  if [ "$(fp "$(cat "$d/token.old")")" = "$(fp "$(cat "$d/token")")" ] || [ "$(fp "$run")" != "$(fp "$(cat "$d/token")")" ]; then echo '8: the old and new values are the same or the running server does not take the new value (fingerprints) - token.old stays' >&2; exit 1; fi
  rm "$d/token.old"
  echo '8 done: on the same server the old shared, new shared and no token are 401, this device is the owner device and the running server takes the new value - token.old deleted'
)
```

`printf` (a shell builtin) hands the token to curl through its config on standard input (`-K -`), so it never sits on a command line.

A ledger moved through this section **after** it passed version 47 did not get its upgrade (step 047) to attribute and lock the empty
actor columns of transition-stage writes (the marker said transition then). Once step 8 is done, run the same attribution and lock once -
a ledger that is already locked answers "already locked" and changes nothing (it does not even take the migrator locks). When there are
empty columns to attribute, it first takes a dump the same way as the pre-upgrade dump (dump directory `/backups`, the "pre-attribution dump"
line of the output) and changes nothing if the dump fails - if the attribution was wrong, roll back from that dump like `fd migrate --rollback`.
The ledger version must match this release's version. It has to run as the owner role, so run it through the migrate service (the
superuser), not the server:

```bash
(fdwhere && cd "$w" && fdc -p "$p" run --rm --no-deps migrate migrate lock-actors)
```

After the lock, shared-token writes from "Rolling back" are refused because they carry no account (the same as a ledger locked by
going to version 47 or later).

**9. A second person.** Issue an invitation link on `/admin` and hand it over yourself (it shows only once). The board is the
server board, so the account sign-in decides what can be read - the old local board's tailnet lock-out check was retired with that
board. The recipient, on their own device:

```bash
read -rs L; printf '%s\n' "$L" | fd login --invite -; unset L
```

Devices of accounts other than the owner's open sessions only in projects **registered** on the server; an unregistered or fingerprint-less
legacy one gets 409 `project_unregistered` (registration is `POST /api/v1/projects`; its CLI comes in the next release). A session open matches
the repository's root commits against the registered fingerprint, and a different repository gets 409 `fingerprint_mismatch`. Auto-registration
on session open is done only for the owner's mount device (the owner account's first-seen live token device) and the shared token, and the server
environment `FD_AUTO_REGISTER=off` turns it off (on by default).

Sessions of devices outside the owner's account are not read from the server's repository mount: their branch, changes and uncommitted paths
come only from **that device's own observations** (`fd agent`) - without one, the card and the `pick` tail say "not observed · overlap
unconfirmed". The same goes for the owner account's other devices. The owner's mount device is read from the mount as before; with the server environment `FD_GIT_READER=observed` they use the observation
when there is one and the mount otherwise (default `mount`). Sessions read from observations show `observed 12s ago`, `quiet: … as the basis`
or `unconfirmed: …` on their board row.

**Removing the repository mount.** Once every device's sessions are read from observations (`observed Ns ago` on each board row), the
server's repository mount can go. Append `compose.observed.yaml` to the `COMPOSE_FILE` line of the selection file
(`COMPOSE_FILE=compose.yaml:compose.postgres.yaml:compose.observed.yaml`). That overlay starts the server without the repository slots
(`FD_REPOS`…) and with `FD_GIT_READER=observed-only` - the server never runs git, and a device's share without a fresh observation is
"unconfirmed". Roster (`.flightdeck.yaml`) health is not reported in this layout. After that, the `/fd-update` comparison lets the first update
that drops the mount through with one warning line and updates a mount-less server as is. The "git read" line of `fd doctor` (with `FD_LANG=en`) says what the
server reads from. **Rolling back**: remove the overlay from that line, write the old mount values (`FD_REPOS=…`) into the selection file and
start by hand - `/fd-update` stops an update that re-adds a mount as "mount differs" (a person decides what to mount).

**Rolling back.** accounts → transition is explicit only: change the line in the selection file to `FD_AUTH=transition` (deleting it
leaves an empty value, and start-up stops) and restart with the same line as in step 6. Outside a container, pass `FD_AUTH=transition`
to the start command. That start writes the marker back to `transition`, after which an empty `FD_AUTH` starts in the transition stage
as it does today. Device tokens keep working, and if you rotated in step 7 only the new value works as the shared principal.
But a ledger that was raised to version 47 or later while in the accounts stage had that upgrade (step 047) attribute the empty actor
columns of transition-stage writes (the account columns of sessions, items, judgments, revisions and machines) to the owner account and
lock them NOT NULL - after rolling back, shared-token writes are refused because they carry no account (writes from device tokens and
screen logins are unaffected). To bring shared-token writes back on that ledger, go down to a version 46 image
(`fd migrate --to 46` - it only lifts the lock and keeps the filled values, so no record is lost).

**Failure rehearsal (do it once on a deployment's first move).** Deliberately leave one window unreopened, stop the server
(`(fdwhere && cd "$w" && fdc -p "$p" stop flightdeck)`) and leave one judgment from that window: it is queued in the outbox with the shared token.
Narrow and start as in step 6, and `fd doctor` on that device counts the entry as one under another credential (the point where the
move stops). Roll back and do the shared-token replay of step 5: exactly one judgment lands in the ledger and pending drops to 0.
`TestCutoverRehearsalReplaysTheOldWriteExactlyOnce` in `cmd/fd` measures the same flow.

## Self-hosting without a certificate

A server that takes other devices over plain `http`, with no certificate (`FD_TLS=plaintext-private`). It is meant for your own PC
(running the container server in the accounts stage - the server inside the container listens on every interface, so with an empty
`FD_TLS` it does not start in `accounts`), an office or home network, and a tailnet. A server reachable from the internet, or a real
service, opens with a certificate over `https` (`FD_TLS=files` or `proxy`, step 1 of "Moving to the accounts stage"). Without a container,
on one machine only, you do not need this section either: `fd serve --addr 127.0.0.1:7420` puts nothing on the network.

**What crosses in the clear.** Passwords, the screen sign-in cookie, device tokens, login codes, the tokens in invite and reset links,
and all the work itself (cards, judgments, the board screens). **Anyone on the same network can read all of it, and can change the
responses to swap out the board screen itself.** There is also no way to check that the server is the real one, so a fake server that
took over the address receives the passwords and tokens. What this mode stops is only using plaintext over a public path, and only where
the actual peer address is measured: by the server (① of step 2) and by fd ("Checked again on every connection" in step 4) - browsers do
not measure it (see "Limits"). **Do not use a password you use anywhere else** - it is the one secret here that is worth something outside this server. The screens say so with the
"Unencrypted connection" mark and banner at the top and a sentence next to the password fields, the device approval and the invite and
reset links. The mode starts only with `FD_AUTH=accounts`: the transition stage's shared token cannot be ended per person or device, so
only credentials that can be ended one by one after a leak (device revocation, sign-out, password reset) travel in the clear.

**Prerequisite - versions.** The server and the plugin on every device must be a version that carries this section. An older server
does not know `plaintext-private` and refuses to start. An older fd does not know plaintext consent and refuses to send credentials to
this server (unless `FD_INSECURE_HTTP=1` is set) - update the plugin on each device and reopen the Claude Code windows (an MCP that was
already running is the old version).

**1. Turn the server on.** Put the lines in the selection file - for a new install, the switched-off file that Prepare step 4 of
"Running on Postgres" created (`/etc/flightdeck/compose.env.off`); for a server already running, the switched-on file
(`/etc/flightdeck/compose.env`). Not in the shell: shell values win over the selection file, so a later `up` from a new shell without them
starts with another transport.

- `FD_AUTH=accounts` and `FD_TLS=plaintext-private`. They go together - with the transition stage the start stops. With `FD_TLS_CERT`,
  `FD_TLS_KEY` or `FD_TRUSTED_PROXY` it stops too.
- `FD_PUBLISH_ADDR=192.168.0.10:7420` - the server host's private IPv4 and port (replace the example address with yours). Recommended: to
  the server inside the container a connection's source address can fold into the bridge gateway (see "Limits" below), so the accepted
  range is decided by this publish address and the host firewall. Empty publishes on every interface of the host (its public IPv6 too, if
  it has one). Bound like this, the server host itself also connects through this address (`127.0.0.1:7420` does not reach it).
- Only if you connect by name: `FD_ALLOWED_HOSTS=nas.local` (a comma list). Connecting by IP needs nothing here (③ of step 2).

For a new install, after Prepare 1-5 append the lines to the switched-off file (your own publish address in place of the
example; add `FD_ALLOWED_HOSTS=…` the same way if you connect by name), then switch it on and start with the block of step 1 of "Quick
start". The token file that block creates, `~/.flightdeck/token`, creates the first admin in step 3. The `curl -s localhost:7420/healthz`
at the end of that block does not reach a server whose publish is bound to a private IP - check at the published address as in the second
block below.

```bash
printf '%s\n' FD_AUTH=accounts FD_TLS=plaintext-private FD_PUBLISH_ADDR=192.168.0.10:7420 >> /etc/flightdeck/compose.env.off
```

For a server already running, put the lines in the switched-on file and restart it with
`(fdwhere && cd "$w" && fdc -p "$p" up -d --build)`. For a ledger used in the transition stage, do steps 2-5 of "Moving to the accounts
stage" first, and in step 6 write `FD_TLS=plaintext-private` together with `FD_AUTH=accounts` (skip the proxy and certificate of step 1).
Either way, check from the server host, at the published address:

```bash
curl -q --noproxy '*' -s http://192.168.0.10:7420/healthz
```

`"auth_mode":"accounts"` and `"tls":"plaintext-private"` mean it is on. If it does not start, `docker logs flightdeck` gives the reason.
Once up, a warning line in the same log says what crosses in the clear and what range is accepted. For `fd serve` outside a container,
give the same values on the start command:
`FD_DB='postgres://…' FD_AUTH=accounts FD_TLS=plaintext-private FD_TOKEN="$(cat ~/.flightdeck/token)" go run ./cmd/fd serve --addr :7420`.
It starts when the listen address is every interface (`:7420`), a private IP or a name, and refuses a public IP literal (a name is checked
once more against the address it bound).

**2. What it accepts.** On every connection the server checks three things in order. If any fails, it answers 403 `transport_refused`
before credentials or the sign-in form are reached (`/healthz` too).

- ① The connection's source address must be on the list: loopback (`127.0.0.0/8`, `::1`), private IPv4 (`10.0.0.0/8`, `172.16.0.0/12`,
  `192.168.0.0/16`), link-local (`169.254.0.0/16`, `fe80::/10`), `100.64.0.0/10`, IPv6 ULA (`fc00::/7`). A connection that leaves from a
  public IPv6 address is refused even on the same network. `100.64.0.0/10` is there for tailnets (a network WireGuard already encrypts). It
  is also the carriers' shared address space (CGNAT), so a host attached directly to a CGNAT network with a port forward opened can be
  reached by other subscribers of the same carrier.
- ② There must be no forwarding header (`Forwarded`, `X-Forwarded-*`, `X-Real-IP`, `Via`, `X-Client-IP`, `True-Client-IP`,
  `CF-Connecting-IP`, `Tailscale-User-*` and the like). Only direct connections are taken - to put a proxy in front, end TLS at that proxy
  and open with `FD_TLS=proxy`.
- ③ The Host must be a private IP literal (the list in ①), `localhost`, or a name in `FD_ALLOWED_HOSTS`. This stops requests that came in
  through a public address or a DDNS name, and DNS rebinding, on the first request. Write only names in `FD_ALLOWED_HOSTS` (an IP or a
  port stops the start). **Writing a public name breaks what this mode stands on.**

If you connect by name and the server host has a public IPv6, the name may resolve to that IPv6 too, the browser connects over IPv6 and
① refuses it. Bind the listen address to one private IPv4 literal (the `FD_PUBLISH_ADDR` above for a container, `--addr
192.168.0.10:7420` for `fd serve`): no connection opens over IPv6, so the browser connects over IPv4.

Refusals are counted per reason: `flightdeck_transport_refused_total{reason}` on `/metrics` (`peer_unreadable`, `peer_outside`,
`relay_header`, `host`, `forwarded_proto` - all five lines, zeros included), "Transport refusals" in the admin screen's settings table,
and "transport refusals" in `fd doctor`. The server log gets a warning line per reason the first time and at most once an hour after that
(no address or Host value in it). **If `peer_outside` grows, something outside the accepted range reaches this port** - start with the
router's port forwards and the firewall.

**Limits.**

- **Behind NAT or a container, ① cannot tell the outside apart.** With Docker Desktop (macOS, Windows), rootless docker, or a router that
  rewrites the source to its own address, every connection's source folds into one gateway address. Then only ③ is left, and since the
  requester picks the Host, it is not a boundary but a device that keeps honest users off a public path. How to measure: if the request
  address on the `/device` approval screen is a gateway (`172.17.0.1` or the like) rather than your device's address, ① screens out nothing
  in that deployment. Inside a container the start-up warning says so too.
- For the same reason everyone shares one per-address attempt budget (10 a minute) through the gateway address - one person's failures
  block everyone's sign-in, and the request address on the approval screen does not tell devices apart. This mode does not trust forwarding
  headers, so there is no fix.
- **WAN port forwarding, a router DMZ and public tunnels (ngrok, Cloudflare Tunnel, Tailscale Funnel and the like) are not supported.** To be
  reachable from the internet, open with a certificate over `https`.
- **② does not stop relays.** It only roughly picks out requests that passed through a proxy adding those headers. A relay that adds none -
  nginx's default `proxy_pass` (it rewrites Host to the upstream address and adds no `X-Forwarded-For`), HAProxy's http defaults, TCP relays
  such as `ssh -R` or socat - passes all three. Do not put a relay in front of this server.
- **Only the server and fd measure the actual peer address.** A browser connects wherever the name resolves. Take a laptop that uses a name
  to another network (a cafe or hotel Wi-Fi, say) where that name resolves to a public IP, and the browser sends the sign-in cookie to that
  public address first - whether the server there answers 403 or is not this server at all, the cookie has already crossed. Devices that
  leave the network connect by a private IP literal or a tailnet address.
- **Cookies do not separate ports - not even over `https`.** The sign-in cookie `fd_session` is bound to the screen path
  `/fd-<port>-<tail>/` and is not sent to a web app on another port of the same host (a NAS admin screen, say - see the preview notes above), but that app can
  plant a cookie of the same name in this browser. Keep untrusted web apps on another host (put this server on another device or IP) -
  moving to `https` does not lift this.
- On a plaintext origin the browser ignores cross-origin isolation (the COOP and COEP headers). A browser that used `https` under the same
  name can loop on sign-in because of a leftover Secure cookie, or be lifted to `https` by HSTS - connect by IP or clear that site's data.
- The board is the server board (`http://192.168.0.10:7420/`), as is.

**3. The first admin.** On a new ledger, create the first admin on the server host. For a container, run it inside the container - it
uses the container's shared token against the container's own loopback, so the token never crosses the network:
`docker exec flightdeck fd admin bootstrap --login <name>`. For `fd serve --addr :7420` outside a container, on the server host it is
`FD_URL=http://127.0.0.1:7420 FD_TOKEN="$(cat ~/.flightdeck/token)" fd admin bootstrap --login <name>`. Put the login code it prints
(once, 1 hour) into the sign-in screen of the board address printed with it (`http://192.168.0.10:7420/fd-7420-<tail>/`), then on the board's `admin` issue a password reset link for your own account
and open it to set the password (the same as step 2 of "Moving to the accounts stage").

**4. Sign in on each device.**

```bash
fd login http://192.168.0.10:7420
```

Before sending any secret, fd shows the address the secrets will go to and asks (`[y/N]` - only `y` or `yes` allows; an empty line
refuses). Once allowed it requests the device code, and when the sign-in finishes it records that address in this device's
configuration. Type the code shown in the terminal into the browser at `http://192.168.0.10:7420/device`. Then reopen that device's
Claude Code windows (the MCP reads its configuration when it starts). When every device is in, rotate the shared token (steps 7 and 8 of
"Moving to the accounts stage") - in the accounts stage it works nowhere once an admin exists, but rolled back to the transition stage it
has full power again.

- **The consent covers that one address.** fd compares `http`, the lowercased host, the port (80 if missing) and the base path letter by
  letter. A change of IP, port or base path asks again. If `FD_URL` gives another address, or an invite link or a redirect points to
  another address, the consent does not follow and the request is refused before sending (redirects outside the base path are not
  followed). `fd login --invite -`, which signs up through an invite link, asks the same about the address the secrets go to. Signing in
  to an address with the same host and port but another base path does not offer the stored device token as proof.
- **Requests without a token too.** They carry work data (judgment bodies, the project in the path, login codes), so to an address without
  consent only a credential-free `GET /healthz` goes out.
- **Consent carries only an account device token** - only the one `fd login` received and stored in the token file. The transition-stage
  shared token (the `FD_TOKEN` environment variable, the `token` field of `config.json`) is refused before sending even to a consented
  address, even when its value has the device token shape (`fdd_`) - it cannot be revoked per person or device. If refused,
  clear `FD_TOKEN` and get a device token with `fd login`.
- **A server address holds only the scheme, host, port and base path.** With user info (`user:pass@` - Go sends it as Basic auth), a query
  (`?`) or a fragment (`#`), `fd setup --url` and `fd login` neither save nor sign in, and with such an address in the configuration or
  `FD_URL`, every request is refused before sending.
- **An IP literal outside the private range** (`http://203.0.113.5:7420` and the like) is neither asked about nor taken through
  `--allow-http-to` - the per-connection check would not connect to it anyway. Open it over `https`.
- **Non-interactive** (standard input is not a terminal): it does not ask, sends nothing to the server and stops. To allow in advance, add
  `--allow-http-to http://192.168.0.10:7420`, the server address as is (`fd login` and `fd setup`). Given for another address or an
  `https` address, it changes nothing and stops.
- **Checked again on every connection.** Even for an allowed address, fd resolves the name itself and connects only to an IP within the
  range of ①, then checks the actual peer again once connected - if the name resolves to a public IP, not one byte is sent. It does not go
  through an environment proxy (`HTTP_PROXY` and the like). The transport mode the server states on `/healthz` is not grounds for the
  consent (in plaintext, whoever sits in between can make it up).
- `fd setup --url http://…` passes the same gate. Without consent it still saves the address and says that no credentials will be sent
  to it. Hooks, MCP and outbox replays do not ask; they only read the recorded consent.
- **The consent file.** `~/.flightdeck/plaintext-consent.json` (0600), next to the configuration file, keeps the server entry, the address
  and when it was recorded. One per server entry. When that entry's address changes (`fd setup --url https://…` included), the next
  configuration write removes the consent. **Deleting the file withdraws the consent** - from then on this device sends no credentials to
  that address. A running MCP checks the file again on every send and stops from the next request. `fd logout` withdraws that entry's
  consent too (even for an entry with no token). If the file cannot be read (bad format, permissions), this run goes without consent and
  warns, and `fd login`, `fd logout` and `fd setup`, which change the configuration, stop rather than overwrite it - fix or delete it, then
  run again. A file the group or others can write (0620 and the like) counts as unreadable - another user could allow plaintext for this
  device (`chmod 600`). An older fd neither reads nor writes this file.
- **`FD_INSECURE_HTTP=1` is the old escape hatch.** It behaves as before - it sends tokens to any plain `http` address beyond loopback,
  checks no range, and goes through an environment proxy. It does not turn into a consent either. While it is set the prompt neither asks
  nor records, so to move over, keep the variable and record the consent with `fd setup --allow-http-to http://192.168.0.10:7420` (for
  the first server entry, no new sign-in) or `fd login http://192.168.0.10:7420 --allow-http-to http://192.168.0.10:7420`, then unset it.
  While it is set, `fd doctor` gives this command.

**5. Check with `fd doctor`.** In the machine section the "plaintext consent" line gives this device's consent (recorded - address,
server entry and when; none - what to do; not needed - `https` or loopback) and the old escape hatch. In the server section the
"transport mode" line is the value the server stated on `/healthz` (a plaintext warning for `plaintext-private`, "unknown" for an older
server) - which is why the auth line now carries only `auth: mode … · token set …`. Below it, "transport refusals" lists the five reasons
from `/metrics`. The first `/healthz` goes without credentials, so the server state reads even from an address without consent.

**Rolling back to the transition stage.** Rolled back to `FD_AUTH=transition` with `FD_TLS=plaintext-private` still in the selection
file, the start stops (this mode is for the accounts stage only). **Deleting only that line goes back to an empty `FD_TLS` (plaintext)
and switches ①, ② and ③ all off** - a server published beyond loopback then takes the shared token in the clear from any address (with
only a start-up warning). Before deleting the line, bind the publish to loopback (`FD_PUBLISH_ADDR=127.0.0.1:7420`, for `fd serve`
`--addr 127.0.0.1:7420`) or move to a certificate over `https` (`FD_TLS=files` or `proxy`). Delete the `FD_ALLOWED_HOSTS` line as well
(in other modes it stops the start). The rest of rolling back the stage is "Rolling back" in "Moving to the accounts stage".

**Moving up to a certificate over `https`.** Credentials that crossed the network in the clear keep working after TLS is on. Turn on
`files` or `proxy` as in step 1 of "Moving to the accounts stage" (delete the `FD_ALLOWED_HOSTS` line), then:

- First, each person changes their password (a password reset link issued on `/admin`). Every other screen sign-in of that account (the
  session cookies from the plaintext days) and every device token of that account ends - so do this **before** the device sign-ins
  below. Done afterwards, it also ends the device tokens just received and `fd login` has to be run once more.
- On each device change the server entry's address first: `fd setup --url https://<server>:7420` changes the first server entry's address
  and removes its plaintext consent. `fd login https://…` alone sees another scheme as another server and creates a new entry - the
  repositories stay bound to the old `http` entry. A repository bound to an entry other than the first is bound again, after signing in to
  the new entry, with `fd project register --server <new entry>` in that repository.
- Then get a new device token with `fd login https://<server>:7420`. With the address changed, fd does not offer the old token as proof,
  so a new device row is created. The plaintext-era device rows of accounts whose password was changed are already revoked - revoke the
  rest in the device list on `/admin` (until revoked, the old tokens work).
- Check without `FD_URL` that it points to `https`: the server address in `env -u FD_URL fd whoami` and the "plaintext consent not needed"
  line in `env -u FD_URL fd doctor`. Run them inside the repository (the repository binding picks the server).
- If the shared token ever crossed the network in the clear, rotate it (steps 7 and 8 of "Moving to the accounts stage").

## Attachments

Attaching images, videos and files to card and judgment bodies. There is the server surface (upload, ask, download, reference), the
`fd` side that uploads a file and turns it into a body line ("Uploading from this device" below), the board's attachment view ("Viewing
on the board" below) and fixing pre-migration bodies ("Fixing old bodies" below).

- **Body line.** One line shaped `그림: att:sha256:<64 lowercase hex> original-name.png` (`그림` image · `영상` video · `파일`
  file). Every path that writes a body (MCP, REST, CLI, hooks, screens) reads these lines and makes references - nothing else to
  do. A reference is made only for bytes you uploaded, or bytes a card or judgment you can see already references. The write
  response header `Fd-Attachment-Refs` reports the result: `added=<n>`, and when lines did not take
  `; refused=<k>; first=<sha>:<code>,…` (the first 4 only - the refill below returns every refusal as JSON). The reason codes are
  `unavailable` (no bytes, or you cannot see them) · `account_required` · `over_limit` (64 per body) · `store_unavailable`
  (attachments are stopped - the body is still saved) · `denied_name` (the base name is hidden or secret-shaped - the upload does
  not carry a name, so it is checked here. It uses the same substring rule as the device, so a name like `keyboard.png` is caught
  too). For lines that did not take, upload the bytes (or wait for attachments to run again) and then refill with
  `POST /api/v1/attachments/refs` (`{"project", "item_id"}` or `{"judgment_id"}`) - the body is not sent again. While attachments
  are stopped this request is 503. A refill does not lift `denied_name` - fix the name on that line and write the body again
  (the `fd` tail and the board show that reason separately).
- **Who sees them.** Only active accounts (web sign-in, device token). The shared token and no authentication can neither upload
  nor view. The download address is `<server>/att/<sha256>` (with a device token header; browsers use `<board address>att/<sha256>` inside the board - links outside it move there), and it opens only while you can see a card or judgment that
  references those bytes (even the uploader gets 404 when nothing references them).
- **Place.** compose uses `~/.flightdeck/attachments` (container `/data/attachments`) - no new volume. The `LEDGER` file at the top
  of the place identifies the ledger that uses it (the same value as the ledger identity in the pre-upgrade dump name).
- **Limits.** The `FD_ATTACH_*` variables in "Configuration" above. Over one item's limit is 413; over the server total is 507.
  When only the bytes of an attachment you uploaded were lost, uploading the same file again is accepted even with the server
  full (it adds nothing). The amount in use is "첨부 사용량" (attachment usage) on `/admin`.
- **Deadlines.** The body must keep coming within 60 seconds per read and finish within 30 minutes overall - otherwise 408
  `attachment_timeout`. While the server is going down a new upload is 503 `attachment_draining` (upload again a little later).
- **Reverse proxy.** With a proxy in front, keep it from collecting the body first and raise its size limit. For nginx:

  ```nginx
  location /api/v1/attachments/ {
      client_max_body_size 200m;     # at least FD_ATTACH_VIDEO_MAX
      proxy_request_buffering off;   # do not land 200 MiB on the proxy's disk first
      proxy_read_timeout 1800s;      # the server's whole-upload deadline (30 minutes)
      proxy_pass http://127.0.0.1:7420;
  }
  ```

  Caddy is `request_body { max_size 200MB }` (it does not collect the body). A server listening directly has nothing to do.
- **Checking.** The "attachments" line of `fd doctor` and `attachments` in `/healthz` (`{"ok":true}`). Off is `attachments_off`;
  stopped is one of the reason codes below.
- **Keeping.** There is no way yet to delete a referenced attachment. An attachment with no reference is deleted by the server
  itself after 7 days.

### Uploading from this device

Before sending a write, `fd` uploads the files on the `그림: /path` · `영상:` · `파일:` lines of its body (add · note · finish and its
follow-ups · amend, through MCP, the CLI and the worker close hook alike) and turns them into `att:sha256:…` lines. **It is off by
default for now** - only with `FD_ATTACH=1` (or `true` · `on` · `yes`, case-insensitive) are lines rewritten; when off, the same bytes as
before are sent. When on, path lines outside the allowed folders (and, while no repositories are bound yet, repository file lines too)
become a base name and a reason, and the path does not stay in the body. So the default turns on only after repository files can be
uploaded (the local board retired in 0.104 could not draw `att:` lines - the server board draws them).

- **Which files.** Only files inside folders that belong to the session doing the write: that Claude session's scratch (under
  `/tmp/claude-<uid>/<…>/<session id>/`), and the server entry's allowed folders (`attach_roots`, set with `fd attach --allow <folder>`).
  Everything under the Claude temp folder (`/tmp/claude-<uid>`) is a guarded zone - a run that cannot prove its session (`FD_SESSION`,
  CLI outside a session, another harness) or another session's scratch cannot upload from it even when an allowed folder covers it
  (`세션을 몰라 스크래치 허용 없음` · `다른 세션 스크래치`).
- **Allowed folders.** `fd attach --allow <folder>` records, on the server entry whose token this run's requests use, the folder, the
  server address it was granted for (`attach_roots_for`) and the folder's identity (`attach_roots_id`). The folder is not used for
  writes to another server, after the address changes, or after the folder was removed and recreated or its link target changed -
  grant it again (`fd doctor` points this out). `--disallow` also removes folders written as `~/…`. The config is read again for every
  write, so a running MCP follows a revocation from its next write. If a config file (`config.json` · `servers.json`) is owned by
  someone else or writable by group or others, allowed folders are not used (`chmod 600`). Overly broad folders such as home, `/`,
  volume or mount roots cannot be granted. Writes sent with `FD_TOKEN` (the shared token) do not use allowed folders.
- **What is refused.** Symbolic links (last segment), hard links, non-regular files (FIFOs, devices), empty files, hidden paths,
  secret-looking names (the board's rules - with overlapping allowed folders the upper folder's view counts too, and for the scratch the
  segment that comes from the working folder's name is not checked - variants such as `id_rsa.txt` · `prod.env.json` are caught too),
  files whose copy has a private key or secret value header starting within the first 512 bytes (`비밀 꼴 내용`, UTF-16 too, the board's rule - the server refuses the same in the upload body again - new uploads only, and old clients see it as `서버 오류 422`, a retryable failure - new clients treat other server 4xx errors as needing a fix too), extensions that cannot be shown, files ignored by a git repository
  inside the scratch (refused when that cannot be decided), files over the kind's limit, and files past the 1 GiB copy total of one
  write. The decision uses the real path of the opened file handle, and the uploaded bytes are a copy taken from that same handle
  (swapping the path after the decision cannot send another file). Attachment requests do not follow redirects.
- **Result.** A line that could not be uploaded becomes `그림: (못 올림: a.png, 허용 폴더 밖)` - the local path never goes to the server.
  Lines already in the `att:` · `(못 올림:` forms are rebuilt too: the name keeps only its base name and the reason only a fixed text.
  The write itself always goes. The tail is `첨부: 새로 올림 n · 이미 있음 n · 못 올림 n` plus one line per file. Failures that may pass on
  a retry of the same file (unreachable, time limit, busy, server error 5xx and so on) get a `다시:` command to upload again (in the CLI
  with the original path, target, project and kind). Conditions on this device or the server (auth, quota, a server that does not know
  attachments and so on) are retried too, with `다시 하기 전(reason): …` saying what to do first. Failures that give the same answer again
  (policy refusals, missing file, permissions, over 64, server error 4xx, size limits and so on) get `고칠 길(reason): …`, plus a `고친 뒤:`
  command when the same path can be uploaded after the fix (missing file, permissions, outside the allowed folders and so on). The decision
  is one table (`attach.NextOf`), the same one behind the result lines and exit code of `fd attach --backfill`. Judgments (note · finish) cannot be rewritten, so leave the new reference line in a
  new note. Uploading the same bytes a second time ends with one HEAD (0 body bytes).
- **Retrying.** Repeating the same write (same server, principal and original text) within 24 hours after its response was lost sends
  the first rewrite as it was (same idempotency key, same bytes) - no second judgment is made. When two arrive at once, the one recorded
  first wins. If that record cannot be saved, the write is not sent and fails. So a file overwritten at the same path and written again
  with the same text within 24 hours sends the old sha - change the text or use `fd attach`.
- **`fd attach <path> [--item <id>] [--kind 그림|영상|파일] [--project p]`.** Uploads one file under the same rules and prints its `att:`
  line (one path only - a path with a line break is refused). With `--item` it also prints the `fd amend` command (with the project)
  that replaces the card's failed line (it does not rewrite the card itself). `--allow` · `--disallow <folder> [--server <name>]` edit
  the allowed folders.
- **amend.** The current body is read with the same project, card and session; lines already there stay as they are and only new
  lines are rewritten. If the current body is unknown, nothing is changed.
- **Time limit.** All uploads of one write (copy and hash included) must finish within `FD_ATTACH_TIMEOUT` (default 120 seconds,
  inside the request time limit); lines past it are `시간 초과`. When the server answers 401 · 403 · 507 · 429 · 503 or does not know
  attachments, the remaining lines become failed lines without further round trips.
- **Threat model.** It stops files leaking by mistake, to another server, or from another session. A hostile process running as the
  same user (forging the session id, copying files) is out of scope. Path comparison does not change case or Unicode normalization -
  a differing form is refused.
- **Old servers.** A write to a server that does not know attachments has its lines rewritten to `서버가 첨부를 모름`. To turn the
  feature off, unset `FD_ATTACH` (`0` works too). When off, even the worker close hook's follow-up merging sends the same bytes as the previous version.
- **Outbox.** When on, an old outbox entry that still holds raw path lines is held on its own (the decision cannot be made in another
  process) - the other entries for the same server keep going and the hold does not count as a replay try. `fd doctor` lists the held
  keys, and `fd attach --send-held <key>` sends that one entry as it is (only when you choose to let its local path text reach the server).
  To send them all as they are, turn `FD_ATTACH` off (unset or `0`) and replay once.
- **Limit.** A `그림: /path` line right after another convention line with an empty value (`사람:` and so on) is read as that line's
  value, as by the board and server, and is not rewritten (the board does not draw it as an image either) - put a blank line between.

### Viewing on the board

The card detail's "첨부" (attachments) section draws the image · video · file lines of the body (and of judgments) in line order.
Everyone looking at the same card sees the same list - the bytes are always judged again by `/att/<sha256>`.

- **Images** are a grid the browser scales down (the server makes no thumbnails); a click opens the original in a box, and from there in a
  new tab. Kanban cards show up to the first 3 images the card references, small.
- **Videos** are a player. Fetching uses range requests (206), so playback starts after the first part and seeking fetches only that range.
- **A video** that cannot be fetched or that this browser cannot play shows a note and a download link instead of an empty player.
- **Text** (what the server judged `text/plain`) is a folded section. `.log` and text over 1 MiB fetch only the last 256 KiB and show the last
  200 lines; `.md` is drawn with the board's markdown (no remote images). The first text is unfolded. Received bytes stop at 256 KiB for a
  tail read and 1 MiB for a whole read - even if a proxy in front ignores the range request and sends the whole file, no more is read and
  nothing is unfolded (range answers have their `Content-Range` checked). UTF-16 text is read in that character set. Markdown over 5000 lines ·
  20000 nodes · 8 nested quotes (card bodies too) is shown as plain text.
- **Download only**: a name with `svg` · `html` · `htm` · `xhtml` · `xml` in any of its extensions (case-insensitive, `a.SvG` ·
  `report.html.md`) is never unfolded, even when the bytes were judged an image or text (kanban thumbnails go through the same judgment). PDF
  and every other format are downloads too. The server too serves them with `Content-Disposition: attachment` · `nosniff` · a `sandbox` CSP,
  so they never open as a document on the board's origin. The downloaded file name is `att-<first 12 of the sha>` plus the extension of the
  judged format (`.txt` · `.pdf` · `.zip` · `.gz`) - the written name is not used.
- **Line display.** An `att:` line without a reference or without bytes shows as "참조할 수 없는 첨부" (attachment that cannot be referenced),
  a `(못 올림: …)` line as "그림을 못 가져왔다 · a.png" (could not fetch the image), and a pre-migration local path line (starting with
  `/` · `~/` · `~name/` · `C:\` · `\\` · `file:`) as "그림이 서버에 없다 · a.png" (the image is not on the server - the path is never requested).
  In the card detail's body and attachments sections only the base name shows and the path and the device-side reason stay out - this tidies
  the screen and is not a security boundary: the raw fields of the detail JSON, the decision log view, judgment search and the revision
  history show the original text. Attachment lines appear once, in the attachments list, and are left out of the card body section and of
  judgment bodies. Directive-shaped lines inside a code block (``` · ~~~) are examples, so they are neither drawn nor rewritten as
  attachments. When attachment references cannot be read, those lines show as "확인 못 한 첨부" (unchecked attachment) and the board says
  the read failed instead of "no attachments". `fd attach --backfill` only rewrites lines starting with `/` · `~/`.

### Fixing old bodies

Bodies written before automatic attachments still hold local path lines such as `그림: /Users/…/a.png`. While those files are still on the
device, the owner runs this once:

```bash
fd attach --backfill --root <folder> [--root <folder>…] [--project p]          # dry run: only shows what would be uploaded and fixed
fd attach --backfill --root <folder> [--root <folder>…] [--project p] --apply  # uploads and fixes
fd attach --backfill --root <folder> --item <id>                               # looks at one body someone else wrote (dry run)
fd attach --backfill --root <folder> --item <id> --body-sha <prefix> --apply   # fixes only that body as seen
```

- **Targets** are only the bodies of the project's open and claimed cards. Closed cards and judgments stay as they are (the revision history
  keeps showing the old body).
- **By default only bodies you wrote.** A card is fixed only when the write that created it and every revision that changed its body were
  this account (and, when the writing device is known, this device). The rest show only as "skipped: a body someone else wrote (who)" - uploaded
  bytes are visible to every account on the server, and a path already showing in a body is no consent to publish that file. Look at someone
  else's body one at a time with `--item <id>` (dry run) and fix it only by also passing the body hash prefix printed there as `--body-sha`
  (if the body changed in between, it is refused - look again).
- **`~/` is the HOME of whoever runs it.** A `~/Desktop/shot.png` someone else wrote points not to their file but to the file of the same
  name on this device.
- **Uploaded files** are only files inside the folders given to this run with `--root`, judged as automatic attachments are (links · hidden ·
  secret-looking names · secret-looking contents · extensions · limits). Lines outside those folders or that failed to upload **stay exactly as written** - they are not
  turned into failure lines, so give more folders and run again. Folders that are too wide, such as home or `/`, and hidden folders right under
  HOME (`~/.config` · `~/.ssh` and below) are refused.
- **Options that do not go with it** (`--server` · `--kind` · `--allow` …) are refused before anything is read (exit code 2). The target server
  is the current connection, and the first output line shows that server and the project.
- **The dry run** (default) writes nothing to the server (attachment HEAD · PUT 0, fixes 0) - it reads only the target list, who you are and
  the limits.
- **Fixing is conditional.** A card is fixed only when the body hash and open state read with the list are still the same at the moment of the
  write (a dedicated route, `POST /api/v1/items/{id}/amend/conditional`). If someone edited or closed it in between, the answer is 409
  (`amend_body_changed` · `amend_item_closed`), nothing is overwritten and the card is reported - run again to judge against the current body.
  Against an old server that does not know this route it stops at the list, and if the server went back to an old version after the list was
  read the fix fails (nothing is overwritten - the uploaded bytes have no reference and the server deletes them after 7 days). The body sent
  for the fix does not go through automatic attachments again (files outside `--root` do not leave through the usual allowances). The revision
  reason is recorded as `첨부 backfill: …`.
- **Exit codes**: 0 = everything fixed or only expected skips (outside the folders · missing files · permissions · server error 4xx ·
  someone else's body - "그대로" and the way to fix it per line), 1 = retryable failures (auth · quota · network · time · server error 5xx -
  "못 올림(다시 할 것)" per line) · not overwritten · the chosen item could not be done, 2 = arguments.

### When attachments stop

The server stays up and only attachments stop (upload and download answer 503 `attachment_store_unavailable`; references in body
writes are refused as `store_unavailable` and the body is saved). The reason is in one ERROR line of the server log. The server
does not fix `LEDGER` by itself - recording another ledger's bytes as this ledger's would mix in someone else's attachments. After
fixing, restart the server (only `attachment_store_locked` clears by itself - the server retries every 5 seconds).

| Reason code | Meaning | Fix |
|---|---|---|
| `attachment_store_mismatch` | `LEDGER` belongs to another ledger | Another ledger's place is mounted, or the ledger was restored to another cluster or another database name. Mount the right place. If the bytes are this ledger's, stop the server, write the "this ledger is …" value from the ERROR line as one line into `LEDGER`, then start it |
| `attachment_store_unmarked` | Not empty and no `LEDGER` | Nobody knows which ledger the bytes belong to. If they are this ledger's, write the "this ledger is …" value from the ERROR line into `LEDGER`; otherwise mount an empty place |
| `attachment_store_empty` | The ledger has attachment rows but the place is empty | The volume is not mounted - check the mount and `FD_ATTACH_DIR`. If you accept the bytes are lost, write the "this ledger is …" value from the ERROR line into `LEDGER` in the empty place and start (lost attachments are 404, and uploading the same file again fills them back) |
| `attachment_store_locked` | Another process holds the same place | Two servers use the same place. Stop one - the other takes the place again within 5 seconds (no restart needed) |
| `attachment_store_unsupported` | This platform has no file locks | Run on Linux or macOS |
| `attachment_store_io` | Could not create or read the place, could not read the ledger identity, the file lock call failed, or the secret scan of stored attachments could not read a directory | Check the place's permissions (`FD_UID`), the disk and the file system (does it support locks) |

### Stored attachments that look like secrets

The server refuses an upload whose body starts with a private key or secret value header. Bytes that old clients uploaded before that
check existed are scanned once when the attachment place opens: only the head of each file is read, and files that match the same
check are moved to `held/` in the attachment place. A held attachment answers 404 to download and HEAD, and uploading the same file
again is refused with `attachment_secret_content`. Nothing is deleted - the key already reached the server, so rotate it, then check
the files in `held/` and delete them with "Purge attachment" on the admin screen (below). Until then the ledger row of a held attachment
stays and still counts toward the used quota - removing the line from a body keeps the old reference (the revision history still shows
the old body), so the sweep does not free it; "Purge attachment" frees the quota together with the rows and references.

### Purge attachment (admin)

The sweep never deletes an attachment that a card or judgment references. A secret uploaded by mistake, or a `held/` copy above, is
deleted with "첨부 지우기" (Purge attachment) on the admin screen (`/admin`) - only from an admin's browser login (device tokens and `fd`
commands cannot, even for an admin account).

1. Enter the sha256 (64 lowercase hex characters - the `att:sha256:<hex>` line in the body) and a reason, then press "세기" (Count).
   Nothing changes - it shows the ledger rows that go with it (attachment · references · referencing cards · judgments · projects) and
   where the bytes are (placed · quarantined · `held/`).
2. Press "지운다" (Purge) to delete the reference and attachment rows and the bytes in all three places. This cannot be undone. The
   reason, counts and who purged are kept in the event `attachment.purged`. If the attachment was referenced or uploaded again after
   counting, nothing is deleted and you are asked again with the new counts.
3. **The backup copy follows.** Before the rows are deleted, the sha is appended as one line to `PURGED` in the attachment place, and
   at its next check (within an hour) `db-backup` deletes those bytes from the attachment copy under the dump place too
   (`<FD_BACKUP_HOST>/daily/<DB>/attachments/` - "Attachment backup and restore" below). The server knows nothing about any other place -
   older backups made with rsync by hand, copies moved to other machines or media. Delete it there yourself
   (`find <backup place> -name <sha> -delete`). Past daily dumps hold only rows and references, not bytes (rotation deletes them past
   the keep count).

The attachment line in bodies stays (bodies and revision history are not edited) - a purged attachment answers 404 to download. If the
rows were deleted but some bytes were not, the result is `attachment_purge_bytes_left`; purging the same sha again deletes only the bytes
left. If the save result is unknown (`attachment_result_unknown`) the bytes are kept - count again and purge. If a directory of the
byte places (`sha256/<2>/<2>/` · `orphan/` · `held/`) is a symbolic link or not a directory, counting already stops with
`attachment_purge_unsafe_place` (409) and nothing is deleted - links are not followed, so no file outside the volume is deleted. Fix
the place and count again.

- **Server log.** WARN "… removed from viewing" carries the number held (`held` - the count so far even if the scan stops midway) and
  the number scanned (`scanned`). When a file cannot be read or moved, a WARN carries its first 12 sha characters and the kind (`kind` -
  권한 (permission), 입출력 (I/O), 이동 (move), fsync), and that sha stays out of viewing for this run. A download attempt on a held
  attachment logs its first 12 sha characters at INFO. No content, names or raw paths are logged.
- **Scanned once.** Once per version of the check - after a full pass it writes `SECRETSCAN` in the place and later starts skip the scan.
  Any failure leaves no marker, so the next start scans again. If only the marker cannot be written (a full disk, for example),
  attachments stay on and one WARN line is logged. If a directory cannot be read, attachments stop with `attachment_store_io`.
- **While scanning.** On the first start the server listens only after the scan. When it takes the place again after
  `attachment_store_locked`, it is already listening, so only attachments answer 503 during the scan. Either way no key file is served
  before it is moved.
- **When not to trust the marker.** `SECRETSCAN` means "every byte in this place has been scanned", so delete it whenever the bytes
  changed outside the scan: after restoring the place (or only `sha256/`) from a backup copy, or after downgrading below 0.95.5 and
  upgrading again. The backup below leaves the marker out from the start.

### Attachment backup and restore

Ledger dumps (daily dumps, pre-upgrade dumps) hold only attachment rows and references; the bytes live only in the attachment
place. **The dump must come first, then the copy of the place** - the sweep never deletes referenced bytes, so in this order every
reference in the dump has its bytes in the copy. The exception is the admin's "Purge attachment" (above): an attachment purged
between the dump and the copy has a reference in the dump but no bytes in the copy (it was purged, so 404 after a restore is right).

The `db-backup` service does it in that order: after each successful daily dump, under the same lock, it copies the attachment
place (it mounts the same `~/.flightdeck` as the server, read-only) into `attachments/` under the dump place - on the host,
`<FD_BACKUP_HOST>/daily/<DB>/attachments/`. It copies once per dump (the newest dump name goes into `fd-attachments.stamp`); the bytes
are content-addressed, so files already there are skipped and only new ones are copied. The stamp is written only when every
reference in that dump (`attachment_ref`) has its bytes in the copy, was purged by an admin, or is in `held/`. If any is missing or
something fails, the stamp stays and the next check (1 hour) copies again - the log carries the number missing and the first 12
characters of the first sha. Bytes missing from the place itself (after a restore, for example) can never be filled, so purge that sha
with "Purge attachment". When the copy grows as old as the dump limit, `db-backup` is unhealthy.

The only thing deleted from the copy is an admin purge: at every check (regardless of dumps and the stamp), each sha listed in
`PURGED` in the attachment place whose bytes are not in the place's `sha256/` is deleted from the copy too - if the same file was
uploaded again it is in the place, so the copy keeps it. Nothing else is deleted. Setups that ran rsync by hand drop that line, and
delete purged attachments left in those older backups themselves ("Purge attachment" step 3 above).

Only `LEDGER` · `LIMITS` (limits set on the admin screen) · `sha256/` are copied. `SECRETSCAN` stays out - a copy taken before the
move still has the old key files in `sha256/`, and restoring the marker with it would make the server serve those keys without
scanning again. `held/` (bytes removed from viewing) · `orphan/` (quarantined bytes without a row) · `tmp/` · `.lock` · `PURGED` (the
purge marker) stay out too.
If older hand-made rsync backups have `SECRETSCAN`, delete it.

To restore, restore the ledger from the dump (the restore in "Daily dumps of a Postgres ledger"), put the attachment place back
from that copy (`cp -a <FD_BACKUP_HOST>/daily/<DB>/attachments/. ~/.flightdeck/attachments/`, with the server stopped), and delete
`SECRETSCAN` in the place before starting (`rm -f ~/.flightdeck/attachments/SECRETSCAN` - the first start scans the restored bytes
again). Restoring to the same cluster and the same database name keeps `LEDGER` matching. Another cluster or another name
stops with `attachment_store_mismatch`; fix it per the table above.

What restoring only one side loses:

- **Only the ledger (DB dump)**: bytes uploaded after the dump stay in the place but have no row - the server quarantines them
  within a day and deletes them after 7 days (uploading the same file again in between brings them back). A row in the dump whose
  bytes are not in the place is 404 - uploading the same file again fills it back.
- **Only the judgment ledger (`/ledger` JSONL)**: judgments come back but attachment rows and references do not (that ledger has
  no attachments). The bytes in the place have no row, so they are quarantined and deleted after 7 days. Within that time the
  uploader uploads the same file again, and `POST /api/v1/attachments/refs` refills the references per card and judgment.
- **Only the bytes (attachment place)**: nothing is lost while the ledger is as it is now. Attachments uploaded after the copy
  are 404 - uploading again fills them back.

## Postgres ledger

The ledger is Postgres only. `compose.yaml` holds the ledger database (`db`, Postgres 17), a one-shot for the login accounts
(`db-roles`) and the daily dump (`db-backup`), and points `migrate` and the server at that database. `compose.postgres.yaml` stays
as an empty override - it is kept so the old selection file's `COMPOSE_FILE=compose.yaml:compose.postgres.yaml` line still resolves, so
do not remove that line (Prepare 4 below). This version does not open a SQLite ledger (`~/.flightdeck/fd.db`) - the server and
`migrate` refuse before opening the ledger. A ledger built up on the SQLite version moves over through "Upgrade: SQLite ledger to
Postgres" below. **On a SQLite ledger, do not run `/fd-update`; go to that section** - if running the old version's `/fd-update`
already took the server down, the one line at the head of that section starts the old version again.

| Service | Connects as | Path · job |
|---|---|---|
| `migrate` | superuser `postgres` | The socket volume (trust). Raises the schema and runs the manual admin commands (import, export, restore, psql) |
| `db-roles` | superuser | The socket. Creates the two login accounts, checks them and sets their passwords (`deploy/db-roles.sh`). An account that does not match is left alone and the run stops |
| `flightdeck` | the server account (member of `fd_app`) | TCP `db:5432`, a pgpass file |
| `db-backup` | the dump account (member of `pg_read_all_data`) | TCP, a pgpass file |

The superuser has no password (it is initialised with a random value nobody knows). The access rules
(`deploy/pg_hba.conf`) reject the superuser over TCP, IPv4 and IPv6 alike, so only `migrate` and `db-roles`, which mount the
socket volume, can connect as it. Those rules are read from a file baked into the image at every start, so an existing
volume gets them too. `db` publishes no port.

★ **Nothing is mounted from a version directory.** `db`, `db-roles` and `db-backup` run from one image that has the access
rules, the account script and the dump script baked in (`deploy/Dockerfile`, `flightdeck-pg:local`). Bound from the installed
plugin (`…/flightdeck/<version>`), they would break once the cleanup after an update removes that version directory: when a
reboot or a crash makes Docker start `db` again, the source is gone and the ledger database does not come up. The image sets
the file modes too (0644), so `db`'s postgres user reads the rules even from a checkout made under umask 077. After changing
these files, rebuild with `--build` (`/fd-update` starts that way).

### Running on Postgres

The command blocks in this section and in the two procedures below (upgrade, stopped before switching on) are meant to be
pasted into a terminal as they are. The notes inside a block are `: '…'`, not `#`: an
interactive zsh (the default shell on macOS) does not read `#` as a comment (`interactivecomments` is off), so it runs a
`#` line as a command, and a `set -e` block stops on the first one. A block takes its docker queries (`docker ps`, `docker
inspect`) as standalone assignments (`x=$(docker …)`): `[ -n "$(docker …)" ]` and `set -- $(docker …)` read the empty output
of a failed docker as "none" or "stopped" and carry on, while an assignment ends with docker's failure and the block stops
there. Every `up` builds and starts with `--build`: the image names are fixed names that do not carry the version
(`flightdeck:local`, `flightdeck-pg:local`), so when an image built in another version's directory is left, `up -d` starts
from it.

**Setup** - once, as the `FD_UID` user.

```bash
: '1. Two volumes and one network. Fixed names outside any project, so the ledger and the network (its gateway) stay the
   same when each version lives in another directory, and `down -v` cannot remove them. Compose does not create them: if one
   is missing, `up` stops instead of creating an empty ledger or a new network. The names come from the deployment name of
   step 4 (FD_PG_INSTANCE). If you finished this setup on a build from before the network, run only the network line.'
docker volume create flightdeck-pgdata && docker volume create flightdeck-pgrun
docker network create flightdeck-net

: '2. Places outside the mounts of the server (see the star note): the selection file and pgpass, and the dumps. If the
   dump directory is missing, Docker on Linux creates it root-owned 0755 and the first dump cannot write.'
sudo install -d -m 0700 -o "$(id -u)" -g "$(id -g)" /etc/flightdeck /var/backups/flightdeck

: '3. A pgpass for each login account. Owner FD_UID, mode 0600, one line each.'
(umask 077
 printf 'db:5432:flightdeck:fd_server:%s\n' "$(openssl rand -hex 24)" > /etc/flightdeck/server.pgpass
 printf 'db:5432:flightdeck:fd_backup:%s\n' "$(openssl rand -hex 24)" > /etc/flightdeck/backup.pgpass)

: '4. Write the choice down in the selection file. No passwords in it, only locations and names. Which ledger it is (the
   deployment name FD_PG_INSTANCE - the names of the db container, both volumes and the network - and, if you change it, the database
   name FD_PG_DATABASE) lives only in this file. Write it under its switched-off name (.off): switching it on is one step of
   starting or upgrading below. In this version the COMPOSE_FILE line only layers the empty override, but keep writing it - an
   older installed version that reads the same selection file picks the Postgres layout by that line, and the procedures below
   tell from it whether the file is on. If a SQLite ledger narrowed to the accounts stage already has a selection file (FD_AUTH,
   FD_TLS … without an overlay line), its lines are carried over too - upgrade step 7 swaps this file in when it switches on.'
{ cat <<'EOF'
COMPOSE_FILE=compose.yaml:compose.postgres.yaml
FD_PG_INSTANCE=flightdeck
FD_PG_SERVER_PGPASS_HOST=/etc/flightdeck/server.pgpass
FD_PG_BACKUP_PGPASS_HOST=/etc/flightdeck/backup.pgpass
FD_BACKUP_HOST=/var/backups/flightdeck
EOF
  grep -sv '^COMPOSE_FILE=' /etc/flightdeck/compose.env || :
} > /etc/flightdeck/compose.env.off

: '5. Keep these in your shell config. fdc is the head that calls compose; fdrepos reads the repository mounts of the
   running server into FD_REPOS…FD_REPOS4, and fdwhere also reads its compose project (p) and directory (w) into this
   shell. The last line of each is what to give again in a new shell. sql, srvsql and nodump are the three of "Admin
   commands" below - step 6 of the upgrade uses srvsql. fdsamever and fdlast are for the upgrade of a SQLite ledger, when it
   starts the old version again or raises only the copy.'
fdc() {
  if [ -e ~/.flightdeck/compose.env ]; then echo '선택 파일의 옛 자리 ~/.flightdeck/compose.env 는 서버가 쓸 수 있는 /data 안이라 더는 읽지 않는다 - 내용을 확인한 뒤 /etc/flightdeck/compose.env 로 옮기고 다시 돌린다: sudo install -d -m 0700 -o "$(id -u)" -g "$(id -g)" /etc/flightdeck && mv -n ~/.flightdeck/compose.env /etc/flightdeck/compose.env (README 「Postgres 로 띄우기」)' >&2; false; elif [ -n "${FD_PG_INSTANCE+x}${FD_PG_DATABASE+x}" ]; then echo 'FD_PG_INSTANCE · FD_PG_DATABASE 는 셸에서 주지 않는다 - 어느 원장(볼륨 · DB)인지는 선택 파일 /etc/flightdeck/compose.env(꺼 두었으면 .off) 한 곳에 적는다. 셸 값은 선택 파일보다 먼저라 새 셸에서 빠지면 다른 원장으로 뜬다: 값을 선택 파일에 적고 unset FD_PG_INSTANCE FD_PG_DATABASE 뒤 다시 돌린다 (README 「Postgres 로 띄우기」)' >&2; false; elif [ -n "${FD_PUBLISH_ADDR+x}" ]; then echo 'FD_PUBLISH_ADDR 는 셸에서 주지 않는다 - 서버 포트를 게시할 주소는 선택 파일 /etc/flightdeck/compose.env(꺼 두었으면 .off) 한 곳에 적는다. 셸 값은 선택 파일보다 먼저고 빈 값은 모든 인터페이스로 접혀 루프백 묶기를 말없이 푼다: 값을 선택 파일에 적고 unset FD_PUBLISH_ADDR 뒤 다시 돌린다 (README 「계정 단계로 옮기기」)' >&2; false; fi || return
  fdct="${FD_TOKEN-$(cat ~/.flightdeck/token 2>/dev/null || :)}"
  fdca="${FD_AUTH-$(sed -n 's/^FD_AUTH=//p' "${FDC_ENV:-/etc/flightdeck/compose.env}" 2>/dev/null | tail -n 1)}"
  case " $* " in *" up "*|*" config "*) if [ -z "$(printf '%s' "$fdct" | tr -d '[:space:]')" ] && [ "$fdca" != accounts ]; then echo 'FD_TOKEN 이 비었고(공백뿐도) 인증 단계(셸의 FD_AUTH, 없으면 선택 파일의 FD_AUTH= 줄)가 accounts 가 아니다 - 이대로 렌더 · 기동하면 서버가 공용 토큰 없이(무인증으로) 뜬다: 서버가 도는 동안이면 fdwhere 로 읽고, 내린 뒤 새 셸이면 1 이 export FD_AUTH=… 를 냈을 때만 그 값을 주고 서버 토큰을 read -rs FD_TOKEN && export FD_TOKEN 으로 준다(값은 화면에 안 뜬다, README 「다시 돌 때(새 셸)」)' >&2; return 1; fi ;; esac
  FD_TOKEN="$fdct" \
  FD_UID="${FD_UID:-$(id -u)}" FD_GID="${FD_GID:-$(id -g)}" \
  COMPOSE_ENV_FILES="${FDC_ENV:-$([ ! -e /etc/flightdeck/compose.env ] || echo /etc/flightdeck/compose.env)}" docker compose "$@"
}
fdrepos() {
  unset FD_REPOS FD_REPOS2 FD_REPOS3 FD_REPOS4
  mounts=$(docker inspect flightdeck --format '{{range .Mounts}}{{if eq .Source .Destination}}{{println .Source}}{{end}}{{end}}') && { nmounts=$(printf '%s\n' "$mounts" | grep -c .) || docker inspect flightdeck -f '{{range .Config.Env}}{{println .}}{{end}}' | grep -qx 'FD_GIT_READER=observed-only'; } && if [ "$nmounts" -gt 4 ]; then echo "도는 서버의 저장소 마운트가 $nmounts 개다 - 슬롯(FD_REPOS…FD_REPOS4)은 넷이라 다섯째부터 빠진다: 멈추고 묻는다" >&2; false; fi &&
    export FD_REPOS="$(printf '%s\n' "$mounts" | sed -n 1p)" FD_REPOS2="$(printf '%s\n' "$mounts" | sed -n 2p)" FD_REPOS3="$(printf '%s\n' "$mounts" | sed -n 3p)" FD_REPOS4="$(printf '%s\n' "$mounts" | sed -n 4p)" &&
    echo "repository mounts (give again in a new shell): export FD_REPOS='$FD_REPOS' FD_REPOS2='$FD_REPOS2' FD_REPOS3='$FD_REPOS3' FD_REPOS4='$FD_REPOS4'"
}
fdwhere() {
  unset p w FD_REPOS FD_REPOS2 FD_REPOS3 FD_REPOS4 FD_TOKEN FD_AUTH
  fdp=$(docker inspect flightdeck -f '{{index .Config.Labels "com.docker.compose.project"}}') && fdw=$(docker inspect flightdeck -f '{{index .Config.Labels "com.docker.compose.project.working_dir"}}') && [ -n "$fdp" ] && [ -d "$fdw" ] &&
    fdenv=$(docker inspect flightdeck -f '{{range .Config.Env}}{{println .}}{{end}}') && fdtok=$(printf '%s\n' "$fdenv" | sed -n 's/^FD_TOKEN=//p') && fdauth=$(printf '%s\n' "$fdenv" | sed -n 's/^FD_AUTH=//p') && fdnext=$(if grep -qs '^FD_AUTH=' /etc/flightdeck/compose.env; then sed -n 's/^FD_AUTH=//p' /etc/flightdeck/compose.env | tail -n 1; else printf '%s' "$fdauth"; fi) && if [ -z "$(printf '%s' "$fdtok" | tr -d '[:space:]')" ] && [ "$fdnext" != accounts ]; then echo '도는 서버의 FD_TOKEN 이 비었거나(공백뿐도) 못 읽었는데 다음 기동의 인증 단계(선택 파일의 FD_AUTH= 줄, 없으면 도는 서버의 값)가 accounts 가 아니다 - 그대로 올리면 공용 토큰 없이(무인증으로) 뜬다: 내리지 않는다, 멈추고 묻는다' >&2; false; fi &&
    fdrepos && export FD_TOKEN="$fdtok" && if [ -n "$fdauth" ] && ! grep -qs '^FD_AUTH=' /etc/flightdeck/compose.env; then export FD_AUTH="$fdauth"; else unset FD_AUTH; fi && p=$fdp w=$fdw && echo "running server (give again in a new shell): p='$p' w='$w' · auth mode: ${FD_AUTH:+give again in a new shell export FD_AUTH=}${FD_AUTH:-the selection file decides (not handed over from the shell)} · FD_TOKEN is read into this shell (not printed - in a new shell, the read line of \"Running it again\")"
}
sql() { fdc run --rm --no-deps --entrypoint psql migrate -X -v ON_ERROR_STOP=1 "$@"; }
srvsql() { fdc run --rm --no-deps -T --entrypoint sh flightdeck -c 'exec psql -X -v ON_ERROR_STOP=1 -d "$FD_DB" "$@"' sh "$@"; }
nodump() { if ! dumps=$(docker ps --filter label=com.docker.compose.service=db-backup --format '{{.Names}}(once={{.Label "com.docker.compose.oneoff"}})'); then echo 'docker ps failed - cannot tell whether a db-backup container is running: check Docker, then check again' >&2; return 1; fi; if [ -n "$dumps" ]; then echo "db-backup containers are running: $dumps - once=True is a dump started by hand (wait for it to end, then check again); once=False is the service container (stop db-backup in that project, then check again)" >&2; return 1; fi; }
fdsamever() {
  fdsv=$(find "$1/server/internal/store/migrations" -maxdepth 1 -name '[0-9]*_*.sql' 2>/dev/null | sed -n 's|.*/0*\([0-9][0-9]*\)_[^/]*\.sql$|\1|p' | sort -n | tail -n 1)
  fdlv=$(sqlite3 -readonly "$HOME/.flightdeck/fd.db" 'SELECT MAX(version) FROM schema_version' 2>/dev/null) || fdlv=
  if [ -z "$fdsv" ] || [ "$fdsv" != "$fdlv" ]; then echo "the SQLite version that $1 knows (${fdsv:-not read}) is not the version of the ledger ~/.flightdeck/fd.db (${fdlv:-not read - sqlite3 is needed}) - starting with the compose there, the migrate that runs before the server raises the original to that version or the server cannot open the ledger: give the root of an installation or checkout at the ledger's version (README \"Upgrade: SQLite ledger to Postgres\")" >&2; return 1; fi
}
fdlast() { cd "$HOME" && { [ -d flightdeck-sqlite-last ] || git clone https://github.com/Kweiza/flightdeck.git flightdeck-sqlite-last; } && cd flightdeck-sqlite-last && fdgs=$(git status --porcelain --untracked-files=all --ignored) && if [ -n "$fdgs" ]; then echo '~/flightdeck-sqlite-last is not clean (it has modified, untracked or ignored files - see git status) - those files would go into the build and the raise of the copy: nothing is deleted, it stops. Move or delete them by hand, then run again' >&2; false; fi && git fetch -q --tags origin && git checkout -q sqlite-last && [ "$(git rev-parse 'sqlite-last^{commit}')" = 777d366c2536867f6daa00f6675164613375fed6 ]; }
```

- When the selection file is switched on (`/etc/flightdeck/compose.env`), `fdc` hands it to compose as its env file
  (`COMPOSE_ENV_FILES`, the same as `--env-file`). That is the same test the start step of `fd setup` and the `fd-update`
  skill make. With `FDC_ENV` set it hands that file instead (the upgrade runs on the switched-off file before switching it
  on). The compose file (`compose.yaml` - the selection file's `COMPOSE_FILE` line only layers the empty override on top) is
  relative to the directory compose runs in, so run it from the root of the repository (or of the installed plugin). The server token (`FD_TOKEN`) is the shell value (on upgrade and rollback, the one
  `fdwhere` read from the running server), else the server token file `~/.flightdeck/token` — the client config (`config.json`) is
  not read (it is this machine's session credential and may be empty or stale). The user ids are filled in the way `fd-update` does; the
  repository mounts (`FD_REPOS` …) come from the shell as before (`fdrepos`). Shell values win over the selection file, and
  with it the directory's `.env` is not read.
- The first line of `fdc` is the same gate as the start step of `fd setup` and `fd-update` (the same text, in Korean). In
  any of three cases it prints what to do and does not call compose: a file is left at the selection file's old place (see
  the star note below), the shell gives `FD_PG_INSTANCE` or `FD_PG_DATABASE` (even empty), or the shell gives
  `FD_PUBLISH_ADDR` (even empty). The first two decide which ledger
  (volume, database) it is, and shell values win over the selection file: moving with values given in one shell and
  carrying on in a new shell without them would pick another volume (an empty ledger). So they live only in the selection
  file (setup step 4). An empty shell `FD_PUBLISH_ADDR` falls back to the default (every interface) and silently undoes the
  selection file's loopback bind - so it too lives only in the selection file (step 1 of "Moving to the accounts stage"). The gate is followed by `|| return`, not `&&`, and the body ends in the one compose line - zsh does
  not stop the `set -e` block that called a function whose body ends in `if … fi && …` when that function fails (bash does).
- `fdrepos` and `fdwhere` read only while the server runs. They first clear this shell's values (`FD_REPOS` …, `p`, `w`), and
  when they cannot read (the server is down) they fail and leave them empty: the next block never inherits values read
  earlier from another server or at another time. `fdwhere` sets its values only after **every** lookup (project,
  directory, mounts, server env) has succeeded, all at once - when any one fails, all stay empty. Once the server is down, give
  again what their last line printed.
- `fdwhere` also reads the running server's `FD_TOKEN` and `FD_AUTH` into this shell (`export`, never printed), so the up after
  the down (`fdc up`) starts with the same token and auth mode. An empty `FD_TOKEN` (whitespace only too - the server refuses to
  start with one) stops it when the next start's auth mode is not `accounts` - bringing that up would start the server
  unauthenticated. The next start's mode is not the running server's value but the selection file's `FD_AUTH=` line (the last one,
  an empty value meaning the default `transition`), and the running server's value only when there is no such line - a rollback that
  set the file to `transition` and an empty `FD_AUTH=` line stop before the down too.
  `FD_AUTH` goes into the shell only when it has a value and the selection file has no `FD_AUTH=` line: when it is empty or the file
  has that line, the shell's value is cleared and the selection file decides (the default `transition` without one). Shell values
  come before the selection file (empty ones too), so carrying it would let the running server's old value beat a stage written into
  the file (the same text as the up line of `fd-update`). The auth mode is not a secret, so the last line prints it (`export FD_AUTH=…`
  when carried, otherwise that the selection file decides). To carry on in a new shell, run `fdwhere` again
  while the server runs, or once it is down give them with the read line of "Running it again (in a new shell)" below.
- On `up` and `config` (the two commands that render the server's settings) `fdc` does not call compose when `FD_TOKEN` (the
  shell value, else `~/.flightdeck/token`) is empty (or whitespace only) and the auth mode is not `accounts`, and prints what to
  give - `fdc up` in a new shell without the two values after the server is down would start it in the transition mode with no
  shared token (an unauthenticated admin). The auth mode is read in the order compose reads it: the shell's `FD_AUTH` (empty too),
  else the `FD_AUTH=` line of the selection file (the switched-off file too when `FDC_ENV` picks it) - so the accounts stage that
  `fdwhere` left to that line, without handing it over from the shell, passes as well. `ps`, `down`, `run`, `build` and the rest are called as they are.
- The mounts read **one line of docker's output as one path** and fill the slots in order - a path with a space
  (`/repos/team one`) is one path too. `set -- $(…)`, which splits on blanks, would cut that path in two and mount two paths
  that do not exist. More than four lines (there are four slots) would drop the fifth on silently, so the read stops
  instead (the message is in Korean, like the gate). The update chain of `fd-update` uses the lookup lines of these two
  functions word for word (a test compares them).
- Passwords must be printable ASCII without spaces, backslashes or colons. The server (pgx) and the daily dump (libpq) read
  the same file and the two parse anything else differently. `db-roles` refuses a line that does not fit and names its line
  number (never the password).
- If you change the database or account names (`FD_PG_DATABASE`, `FD_PG_SERVER_USER`, `FD_PG_BACKUP_USER`, in the selection
  file), change the pgpass lines too.
- `fdsamever <dir>` checks that the SQLite version that directory (the root of an installation or checkout) knows (the number
  of the last step in `server/internal/store/migrations`) is the version of the ledger `~/.flightdeck/fd.db` (`schema_version`,
  only read with `sqlite3 -readonly`). It stops when they differ or cannot be measured - a SQLite version's compose runs migrate
  before the server and raises the ledger to its version, so the place that starts the old version again (the recovery at the
  head of the upgrade, and B of "Stopped before switching on") must be at the ledger's version to leave the original as it is.
  It compares the step number only (it does not tell apart two commits with the same number). `fdlast` gets the checkout
  `~/flightdeck-sqlite-last` of the last SQLite version (tag `sqlite-last`; if it is there it is not cloned again, only the tag
  is read), checks that the tag is that commit, and moves into it - it changes the shell's directory, so call it in a subshell.
  If the existing checkout's work tree is not clean (`git status` shows modified, untracked or ignored files - edits to compose
  or the steps too) it deletes nothing and stops - the tag's commit can be right while those files go into the build and the
  raise of the copy. That version is for raising only the copy ("The ledger must be at the import version (22)") - unless the
  ledger is at 22 it is not started as the server, except by the recovery that chose to let the original be raised to 22
  (`raise_original=yes` at the head of the upgrade), which starts that version to raise the original.

★ **Keep the selection file, the pgpass files and the dumps outside the server's mounts.** The server runs as the same uid,
mounts `FD_REPOS` (the whole home by default) read-only and `~/.flightdeck` read-write. Inside the home, even at `0600`, the
server could read the dump account's password and the dumps of the whole ledger, and a selection file inside
`~/.flightdeck` is one the server could rewrite: the next update (run by a person, sometimes as root) would trust that
override and those secret locations. That is why compose has no default for the pgpass or dump locations: if one is empty,
`up` stops and names the variable. Do not widen `FD_REPOS` to `/`, `/etc` or `/var`. If a file is left at the selection
file's old place `~/.flightdeck/compose.env`, the start step of `fd setup`, `fd-update` and `fdc` print the command that
moves it and stop.

**Start** - for a new, empty ledger. Switch the selection file on, then start.

```bash
mv -n /etc/flightdeck/compose.env.off /etc/flightdeck/compose.env && [ ! -e /etc/flightdeck/compose.env.off ] &&
  fdc up -d --build && fdc ps -a
curl -s localhost:7420/healthz
```

It worked when `ps -a` shows `db`, `flightdeck` and `db-backup` healthy and `migrate` and `db-roles` `Exited (0)`, and
`/healthz` has `db_ok` and `db_locale_ok` true. On an empty ledger `migrate` lays the baseline first. **To bring a SQLite
ledger along**, do not start this way; follow "Upgrade: SQLite ledger to Postgres" below. If `~/.flightdeck/fd.db` is still
there without the move marker, `migrate` started this way refuses (a new ledger that skipped the move).

**Admin commands** run in the `migrate` service. The ledger (`/data`), the dump directory (`/backups`), psql, pg_dump and
pg_restore are all there, and it connects as the superuser over the socket. Use `--no-deps` while `db` is up. The version
and planned steps are `fdc run --rm --no-deps migrate selfcheck`. Use the three that setup step 5 keeps in your shell config: `sql` is
superuser psql, `srvsql` is psql as the server account on the server's ledger (the server's own `FD_DB`; SQL on stdin), and
`nodump` checks that no `db-backup` container is running (when `docker ps` fails it stops instead of reading "none running").

- **Before running `fd migrate` or a restore by hand, stop the daily dump and check that hand-run dumps have
  ended too**: `fdc stop db-backup && nodump`. pg_dump holds a lock on every table until it ends, and the DDL that raises
  the version fails when it cannot take that lock within lock_timeout (5s). When `fdc up` recreates migrate (new image or
  settings), compose stops the daily dump first and starts it again after migrate succeeds (`restart: true` in
  `depends_on`). `run` and `up --no-deps migrate` do not, and neither `stop` nor `restart: true` touches more than the
  service's own container: a dump started by hand with `fdc run --rm db-backup once` keeps running (`down` leaves it too).
  If `nodump` stops, look at the containers it names: wait for a dump started by hand to end, and stop a service container
  in its own project (which may live in another version's directory).
- **To change the passwords**, edit both pgpass files **in place** (replacing a file with a new one makes it disappear inside
  the containers that mount it), then `fdc up -d --build --force-recreate --no-deps db-roles flightdeck db-backup`. The server reads
  its file once at startup.

★ **There is no way to start on SQLite.** This version's `compose.yaml` is the Postgres layout only, so starting without the
selection file (`docker compose up`, or `fdc up` while it is switched off) does not fall back to SQLite: rendering stops and
names the pgpass place (`FD_PG_SERVER_PGPASS_HOST`) - when the settings do not render, compose changes no container. If it
stopped that way, check that the selection file is switched on and start again with `fdc up -d --build`. If an `fd.db` without
a move marker (`fd.db.moved-to-postgres`) is left in the ledger's place (`~/.flightdeck`), `migrate` and the server refuse (except
`--to 22`, which only lays up to the import version - upgrade step 4). The upgrade leaves that marker after comparing the moved
copy with the Postgres ledger. The only procedure that removes the marker by hand is "Stopped before switching on" below (with
both servers down and after the compare, when going back to the old version).

### Upgrade: SQLite ledger to Postgres

This takes the ledger you built on SQLite into a Postgres ledger. The server is down during the move. This version does not
open a SQLite ledger, so what moves is a consistent copy of the ledger: take the old server down, take the copy with this
machine's `sqlite3`, raise **only the copy** if its version is low, move it into an empty Postgres ledger, and start the new
server only after a separate compare. The original (`~/.flightdeck/fd.db`) is only read. Once the server starts writing to
Postgres there is no way back to SQLite - recovery happens inside Postgres ("Going back after the move" below).

**On a SQLite ledger, do not run `/fd-update`; follow this section.** This version's `/fd-update` stops before taking the
server down when the running server is on a SQLite ledger, but an installed skill of an older version (0.64 or earlier) does not
know that - it takes the old server down, then fails to render this version's compose (the pgpass place) and leaves no server
running. If that already happened, start the old server again **at the SQLite version of the ledger**, then do this section
from the start. ★ **Do not start it on another version** - a SQLite version's compose runs migrate before the server and raises
the original (`~/.flightdeck/fd.db`) to its version (starting on the last SQLite version `sqlite-last` raises it to 22, and the
old version can no longer open it). The line below starts in the directory given as `o` only when it is at the ledger's version
(it uses `fdsamever` and `fdc` from preparation step 5 - the preparation starts nothing, so put it in place first). `o` is the
installed plugin of the version that went down, or, if that is gone, a checkout of that version: SQLite version N is the commit
right before the one that added step N+1, and version 22 is `sqlite-last` itself (`~/flightdeck-sqlite-last`, which `fdlast`
gets). For version 21, get it with
`(fdlast && git worktree add ../flightdeck-sqlite-21 "$(git log -1 --format=%H --diff-filter=A sqlite-last -- 'server/internal/store/migrations/022_*')^")`
and give `o=~/flightdeck-sqlite-21` (for another version change the two numbers). If you had narrowed the repository mounts
before it went down, give the same `FD_REPOS` … in the shell first (the token is the shell's `FD_TOKEN`, else the server token
file).

```bash
( set -eu
  if [ ! -s "$HOME/.flightdeck/fd.db" ]; then echo 'the original ledger (~/.flightdeck/fd.db) is missing or empty - the migrate of the old version would make a new ledger there and the server would start on an empty ledger: put the original back in its place, then run again' >&2; exit 1; fi
  if [ "${raise_original-}" = yes ]; then fdlast || exit 1; o=$PWD; else : "${o:?give o the root of an installation at the SQLite version of the ledger}"; fdsamever "$o" || exit 1; fi
  cd "$o"; fdc up -d --build; fdc ps -a
)
```

If you cannot get that version (version 15 and older are not in this repository's history), run the line above with
`raise_original=yes` **only if you choose** to let the original be raised to 22 - it starts in `fdlast`'s checkout instead of
`o`, and that version's migrate raises the original to 22 (it keeps the original from before next to it as
`fd.db.bak-<time>`). Either way it stops before starting anything if the original (`~/.flightdeck/fd.db`) is missing or empty -
the old version's migrate would make a new ledger there. After that the old version is `sqlite-last` - B of "Stopped before switching on" starts in that directory
too (the `w` step 1 reads).

**The ledger must be at the import version (22).** The import only takes versions whose tables and columns match the last
SQLite version (22) - 20 added the account tables and actor columns to 19 and attributed the old rows to an owner account, and
21 added one table (`password_reset`) to 20, and 22 added the assignee and dispatching-session columns to items and filled the
assignee of human-turn items (all three do more than add an index, so the range is one version). This version cannot raise a
SQLite ledger - an older ledger makes step 5's dry run stop, naming the copy's version. Then, outside the block, raise **only the
copy** with the fd of the last SQLite version (tag `sqlite-last` - 0.64.1, the last version that raises a SQLite copy to 22) and
paste the block again (it needs Go). `sqlite-last` is used here only to raise the copy - unless the ledger is at 22 it is not
started as the server by default; only the recovery that chose to let the original be raised to 22 (`raise_original=yes` above)
starts that version to raise the original. The line below gets and checks that version's checkout with `fdlast` from preparation step 5 and
runs in a subshell - it does not change this shell's directory, so paste the block again from the same place (the root of the
repository or of this version's installed plugin). The block pasted again does not take the raised copy again. The original
stays at the old version, and the old version keeps opening it.

```bash
( set -eu; fdlast || exit 1; cd server; go run ./cmd/fd migrate --db ~/.flightdeck/fd-move.db )
```

**Right before moving, count the human-turn rows without an assignee in the whole source ledger (closed cards included) - it
must be 0.** While the old server is still up (before step 1), it is the N on the last line of
`docker exec flightdeck fd admin board-convention --dry-run`: 「바꾸기 전 원장의 담당자 없는 사람 차례 행(닫힌 카드 포함): N」. The line above
it (「남은 열린 카드」) counts open cards after a simulated apply and is not this check - it can be 0 while such rows remain in the
ledger. The Postgres ledger's trigger (a human turn must have an assignee) refuses such rows on INSERT and step 5's dry run stops.
If the dry run exits 1 on an assignee refusal (the owner account is disabled, or there is no owner record), this line still
comes last, after the reason and the guidance - the convention command below is refused the same way, so resolve it as the
guidance says first.
If it is not 0: when there is no account at all, create the first admin with `fd admin bootstrap`; fill the open cards' assignee
with `docker exec flightdeck fd admin board-convention`, and count again with the same dry run. If it is still not 0, what remains
are closed cards (the convention command only changes open cards) - do not move; stop and ask. If the running server is an older
version without that command and line (0.63 or earlier - ledger version 21 or lower), skip this check - do not start the old
server again on another version to count (its migrate raises the original, above). For that ledger, when only the copy is raised
(the line above, after step 5 stops naming the version), step 22 fills the empty assignee of human-turn (`status:human`) rows
with the owner account (when there is one), and any row left is refused by step 5's dry run through the Postgres ledger's
trigger - then nothing is committed and the original is unchanged, so stop and ask.

**Step 0 is setup, step 1 reads values into this shell, steps 2-8 are one block.** Step 0 is setup steps 1-5 of "Running on
Postgres" (volumes, network, places, pgpass, switched-off selection file, shell functions): do not switch it on or start it. Before
taking the old server down, step 2 checks that this version's network exists and, when the running server trusts its own network
gateway with `FD_TLS=proxy`, that this version's network gateway is inside the switched-off file's trusted addresses - this
version joins a fixed-name network, so its gateway differs from the old version's. This machine
needs `sqlite3` **3.28.0 or later** (step 3 takes the copy of the read-only original with `VACUUM INTO`, and `VACUUM INTO` takes a
read-only original from 3.28.0 - if it is missing or older, the block measures its version and stops before step 2, before the old
server is taken down). Steps 3
and 6 fingerprint the original with `openssl` (the one setup step 3 uses). Step 1
reads the running server's compose project and directory and its repository mounts into this shell. They cannot be read
once the server is down, so its last two lines are what to give again in a new shell ("Running it again" below). The block
is a subshell under `set -eu`, so the first command that fails stops the whole block where it is and no later step runs:
nothing moves while the old server is still up, and a failed compare never leaves the marker in the ledger's place or switches
the selection file on. The last "n done" line shows where it stopped. Fix the cause and paste the same block again: it skips
what is done (2-5 once the marker next to the copy is there, 2-6 once the selection file is on). **Run it from the root of the
repository (or of this version's installed plugin).**

```bash
fdwhere
```

```bash
( set -eu
  on=/etc/flightdeck/compose.env; off=$on.off; d=$HOME/.flightdeck
  copy=$d/fd-move.db; cmark=$copy.moved-to-postgres; mark=$d/fd.db.moved-to-postgres
  srcprint() { for f in fd.db fd.db-wal; do if [ -s "$d/$f" ]; then n=$(wc -c < "$d/$f") && h=$(openssl dgst -sha256 < "$d/$f") || return 1; printf '%s %d %s\n' "$f" "$n" "$(printf '%s\n' "$h" | sed 's/.* //')"; else printf '%s -\n' "$f"; fi; done; }
  srcsame() { was=$(cat "$1") && now=$(srcprint) && [ "$now" = "$was" ]; }
  srvgone() { names=$(docker ps -a --format '{{.Names}}') || return 1; if printf '%s\n' "$names" | grep -qx flightdeck; then echo "$1: the server container (flightdeck) is still there - take it down in its project, then run again" >&2; return 1; fi; }
  offkeeps() { left=$(grep -svxF -f "$off" "$on" || :); if [ -n "$left" ]; then keys=$(printf '%s\n' "$left" | sed 's/=.*//' | sort -u | tr '\n' ' '); echo "$1: the selection file ($on) has lines the switched-off file ($off) lacks - switching on would lose them: fix them in $off (one line per key) and paste again - the keys of those lines (see the values in that file): $keys" >&2; return 1; fi; }
  : "${FD_REPOS:?run step 1 first (in a new shell, give its last two lines again)}"
  unset FDC_ENV
  if grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on" && [ ! -e "$mark" ]; then
    echo "the selection file ($on) is on but there is no move marker ($mark) in the ledger's place - before the move, rename it to $off and run again" >&2; exit 1
  fi
  if ! grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on"; then
    if [ -e "$mark" ] && [ ! -e "$cmark" ]; then
      echo "the ledger's place has the move marker ($mark) but there is no copy marker ($cmark) - a move with the old version's block stopped: do not go on with this version's block (\"A move that stopped with the block of the old version\" under \"Stopped before switching on\")" >&2; exit 1
    fi
    if [ ! -e "$cmark" ]; then
      : "${p:?run step 1 first}" "${w:?run step 1 first}"
      if [ ! -e "$copy" ]; then
        sv=$(sqlite3 -version 2>/dev/null | sed -n '1s/^\([0-9][0-9]*\.[0-9][0-9]*\)\..*/\1/p') || sv=
        if [ -z "$sv" ] || ! printf '%s\n' "$sv" | awk -F. '{ exit !($1 > 3 || ($1 == 3 && $2 >= 28)) }'; then
          echo "sqlite3 on this machine is missing or older than 3.28.0 (${sv:-none}) - step 3 takes the consistent copy of the read-only original with it (VACUUM INTO), which takes a read-only original from 3.28.0: install or update it (sudo apt-get install sqlite3 on Debian and Ubuntu; macOS has it), then paste again. Nothing has changed yet" >&2; exit 1
        fi
      fi
      : '2. Take it down from the directory of the old version and check that no container of that project is left (hand-run
         ones too) and that no project has a server container (flightdeck). Before taking it down (while the old server
         container is there) measure the network and trusted address of this version: whether the switched-off file holds all
         lines of the switched-on one (the same judgment as when step 7 switches on - the file step 7 switches on is the file
         measured here), and, running a one-off flightdeck container of this version with the switched-off file (without the
         network compose stops naming it), whether the network gateway of this version is inside the switched-off file trusted
         addresses when the running server trusts its own network gateway as a single-address entry (deploy-diff --proxy-peer).'
      names=$(docker ps -a --format '{{.Names}}')
      if printf '%s\n' "$names" | grep -qx flightdeck; then
        offkeeps 2 || exit 1
        fdins=$(docker inspect flightdeck)
        export FDC_ENV="$off"; [ -f "$FDC_ENV" ]
        fdcfg=$(fdc config --format json)
        if ! printf '%s\n%s\n' "$fdins" "$fdcfg" | fdc run --rm --build --no-deps -T flightdeck deploy-diff --proxy-peer; then
          echo "2: stopped before taking anything down - nothing changed. If the line above says the network is missing (declared as external, but could not be found), create it with the network line of setup step 1 in \"Running on Postgres\". If it names the trusted address (proxy-peer), fix the FD_TRUSTED_PROXY list in $on and $off the same way as that line says (replace only the old gateway entry, the others stay). If it is a start refusal, fix those fields in both files the same way. Then paste again" >&2; exit 1
        fi
        unset FDC_ENV
      fi
      (cd "$w" && fdc -p "$p" down)
      left=$(docker ps -aq --filter label=com.docker.compose.project="$p")
      if [ -n "$left" ]; then echo "containers of the old version's project ($p) are left - take them down there, then run again" >&2; exit 1; fi
      srvgone 2 || exit 1
      echo "2 done: it is down"
      : '3. Take a consistent copy of the ledger (fd-move.db) - its first line checks again that no server container is left.
         sqlite3 opens the ledger read-only (-readonly) and takes the copy with VACUUM INTO: it carries the commits that are only
         in fd.db-wal (cp loses them) and leaves the original (fd.db and fd.db-wal) unchanged (a read-only connection does not
         checkpoint when it closes). It is written as .part and then moved, so no half-written copy is left. The fingerprint
         (size and sha256 - a missing file and a 0-byte file are the same "-": an empty fd.db-wal left by a read-only
         connection is not a write) of the original is measured before and after the copy, and only when the two are the same are the
         copy and that fingerprint (fd-move.db.source) kept - if they differ (something wrote to the original during the copy)
         the copy is thrown away and it stops. Step 6 compares the original with that fingerprint again right before leaving
         the marker in the place of the ledger. If the copy is already there it is not taken again - a copy raised with
         sqlite-last is not overwritten. But if the original differs from that fingerprint (the old server wrote to it after
         the copy was taken), it stops.'
      srvgone 3 || exit 1
      if [ -e "$copy" ]; then
        if ! srcsame "$copy.source"; then echo "3: the original (fd.db, fd.db-wal) differs from its fingerprint ($copy.source) taken with the copy ($copy), or could not be measured - the old server wrote to it after the copy was taken, or when the copy was taken is unknown: move the copy and its side files (fd-move.db*) to side names and paste again (step 3 takes a new one)" >&2; exit 1; fi
        echo "3 done: the copy is already there - not taken again"
      else
        if [ ! -f "$d/fd.db" ]; then echo "3: there is no ledger ($d/fd.db) - with no SQLite ledger to move, this is not the procedure (start as in \"Running on Postgres\")" >&2; exit 1; fi
        rm -f "$copy.part" "$copy.source.part"
        srcprint > "$copy.source.part"
        (cd "$d" && sqlite3 -readonly fd.db "VACUUM INTO 'fd-move.db.part'")
        if ! srcsame "$copy.source.part"; then rm -f "$copy.part" "$copy.source.part"; echo '3: the fingerprint of the original (fd.db, fd.db-wal) changed while the copy was taken, or could not be measured again - something wrote to the original (a server, another process): the copy is thrown away and it stops. Stop what wrote, then paste again (step 3 takes a new copy)' >&2; exit 1; fi
        mv "$copy.source.part" "$copy.source"; mv "$copy.part" "$copy"
        echo "3 done: the copy is taken"
      fi
      : '4. Build the image of this version from the switched-off selection file, check that the Postgres ledger the selection
         file picks is empty, and lay it only up to the import version (the baseline and the steps above it - stops at version
         22). db starts with it. If the ledger has rows or issued numbers (an earlier run moved, or another ledger is picked),
         it stops without changing the version.'
      export FDC_ENV="$off"; [ -f "$FDC_ENV" ]
      fdc build
      if ! fdc run --rm migrate migrate --to 22 --require-empty; then
        echo 'step 4 stopped - if it says "대상이 비어 있지 않다" (the target is not empty), an earlier run of step 5 committed without the marker, or the deployment name in the selection file (FD_PG_INSTANCE, FD_PG_DATABASE) picks a ledger in use: do not move again, measure with A of "Stopped before switching on". Otherwise fix the cause and paste again' >&2; exit 1
      fi
      echo "4 done: laid up to the import version"
      : '5. Dry run, then move the copy. After committing, the move leaves a move marker (fd-move.db.moved-to-postgres) next to
         the copy. No marker, no further.'
      if ! fdc run --rm --no-deps migrate migrate import-sqlite --from /data/fd-move.db --dry-run; then
        echo 'the dry run of step 5 stopped - if it says "대상이 비어 있지 않다" (the target is not empty), an earlier run may have committed (and been cut off before the marker): do not move again, measure with A of "Stopped before switching on". If it says "원본이 SQLite 판 … 이다" (the source is SQLite version …), raise only the copy as in "The ledger must be at the import version (22)" and paste again' >&2; exit 1
      fi
      if ! fdc run --rm --no-deps migrate migrate import-sqlite --from /data/fd-move.db; then
        echo "the move of step 5 stopped - if the line above says it committed (커밋했다), do not move again: first leave the marker next to the copy on this machine, then paste the block again: touch '$cmark' (the /data/… that line names is the place inside the container - it is ~/.flightdeck on this machine). If it was cut off without that line, measure with A of \"Stopped before switching on\" before pasting again. Otherwise fix the cause and paste again" >&2; exit 1
      fi
      [ -e "$cmark" ]
      echo "5 done: moved"
    fi
    : '6. On the switched-off selection file, compare the copy and the Postgres ledger separately (verify) - both must be at
       the import version (22) and match. Only after they match, leave the move marker in the place of the ledger (not if
       the original differs from the fingerprint of step 3 - it stops), create and check the login accounts (db-roles), and connect as the server
       account to the ledger of the server: the moved tables must be readable and TEMPORARY must be gone. If the compare fails,
       the accounts and the place of the ledger stay as they are - the migrate that runs before db-roles would raise the
       mismatched ledger to this version and change the accounts (above the import version it only adds indexes, empty
       tables outside the import and NULL columns on existing tables, so 7 still compares the raised ledger with the copy - the
       new tables are only checked to exist and be empty, the new columns to keep their shape and be all NULL; step 047 fills the
       empty actor columns with the owner only when the copy carries both an accounts-stage marker and empty actor columns, and then 7
       shows those rows as mismatches), and without the marker in the place of the ledger that migrate sees the
       fd.db left there as a ledger that was never moved and stops.'
    export FDC_ENV="$off"; [ -f "$FDC_ENV" ]
    fdc build
    if ! fdc run --rm migrate migrate verify --from /data/fd-move.db; then
      echo '6: the copy and the Postgres ledger do not match at the import version (22), or could not be compared (line above) - stopping without creating the accounts or leaving the marker in the place of the ledger. If the line above names the version of the source or the target, it is a ledger whose move stopped on an older version: do not go on with this version, follow "A move that stopped with the block of the old version" under "Stopped before switching on". Otherwise measure with A in the same section' >&2; exit 1
    fi
    if ! srcsame "$copy.source"; then echo "6: the original (fd.db, fd.db-wal) differs from its fingerprint ($copy.source) taken with the copy, or could not be measured - if the old server wrote to it after the copy was taken, the Postgres ledger does not have those writes: stopping without leaving the marker in the ledger's place (go back to the old version with B of \"Stopped before switching on\", then move again)" >&2; exit 1; fi
    touch "$mark"
    fdc up -d --build db-roles
    [ "$(docker wait "$(fdc ps -aq db-roles)")" = 0 ]
    srvsql <<'SQL'
SELECT current_user AS account, current_database() AS ledger, (SELECT count(*) FROM item) AS items, (SELECT count(*) FROM judgment) AS judgments;
SELECT 1 / (NOT has_database_privilege(current_database(), 'TEMPORARY'))::int AS no_temp_privilege;
SQL
    echo "6 done: compared, and the accounts are right"
  fi
  : '7. Switch on and start only after comparing the Postgres ledger the selection file picks with the copy - carrying on in
     a new shell compares again before starting. A server container that was only created and never ran (the up of step 8
     stopped before starting the server) never wrote to the ledger, so it is compared. If the server here has already run
     (step 8 started it, then stopped), it is a ledger the server wrote to, so it is not compared with the copy; instead the
     settings that created that server and db (the config-hash label of compose) must equal the settings rendered now from
     the selection file and the repository mounts - only then does the up of step 8 start the same volume and the same
     database without creating them again. Once on, later updates and restarts start on Postgres.'
  srv=$(fdc ps -aq flightdeck); st=
  if [ -n "$srv" ]; then st=$(docker inspect -f '{{.State.Status}}' "$srv"); fi
  if [ -z "$srv" ] || [ "$st" = created ]; then
    fdc run --rm migrate migrate verify --from /data/fd-move.db
  else
    for s in db flightdeck; do
      c=$(fdc ps -aq "$s")
      if [ -z "$c" ]; then echo "7: the server has run but there is no $s container here - cannot measure the ledger the server wrote to: stop and ask" >&2; exit 1; fi
      l=$(docker inspect -f '{{index .Config.Labels "com.docker.compose.config-hash"}}' "$c"); h=$(fdc config --hash "$s")
      if [ "$h" != "$s $l" ]; then echo "7: the settings that created the $s container that ran here differ from the settings rendered now from the selection file, the repository mounts and the token - step 8 could create it again on another ledger (volume, database) or other mounts, so it does not start: give the selection file from when that server started and the last two lines of step 1 as they were, then paste again (see what differs with docker inspect $c and fdc config $s)" >&2; exit 1; fi
    done
    echo "7: the server here has already run - it wrote to this ledger, so no compare with the copy, and the settings that created that server and db are the same as now"
  fi
  if ! grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on"; then
    : 'Switch on. If a SQLite ledger selection file (accounts-stage lines) exists, swap it only when the switched-off file holds all of its lines - preparation step 4 carries them over.'
    offkeeps 7 || exit 1
    mv -f "$off" "$on"; [ -e "$on" ]; [ ! -e "$off" ]
  fi
  unset FDC_ENV
  echo "7 done: selection file on"
  : '8. Start on the Postgres ledger. The health check comes separately after "8 done" - it asks the real endpoint of the
     started service (flightdeck): the published address and port come from compose port (127.0.0.1 when it is published on
     all interfaces), and it is https when FD_TLS in the render (compose config) is files. For https it takes the server
     certificate file (FD_TLS_CERT) out of the container, gives it as the CA to trust (--cacert - verification stays on) and
     connects to that address under the DNS name of the certificate. If it cannot take it out or the certificate has no DNS name,
     it ends with one line "TLS check skipped". It waits a few seconds for /healthz (not through an environment proxy or
     ~/.curlrc), and if it does not answer or db_ok and db_locale_ok are not true the block ends with a non-zero code (step 8
     is already done - do not paste the block again).'
  fdc up -d --build
  fdc ps -a
  echo "8 done: started on the Postgres ledger (start requested)"
  if ! hp=$(fdc port flightdeck 7420) || ! hcfg=$(fdc config --format json); then echo 'health check: could not read the published address of the started server (compose port) or the render (compose config) - look with fdc ps -a and fdc logs flightdeck (step 8 is done - do not paste the block again)' >&2; exit 1; fi
  hh=${hp%:*}; hn=${hp##*:}
  case "$hh" in ''|0.0.0.0|'[::]') hh=127.0.0.1 ;; esac
  htls=$(printf '%s\n' "$hcfg" | sed -n 's/.*"FD_TLS": *"\([^"]*\)".*/\1/p' | head -n 1)
  hu=http://$hh:$hn/healthz; hca=; set --
  if [ "$htls" = files ]; then
    hcrt=$(printf '%s\n' "$hcfg" | sed -n 's/.*"FD_TLS_CERT": *"\([^"]*\)".*/\1/p' | head -n 1); hca=$(mktemp); hcn=
    if [ -n "$hcrt" ] && fdc cp "flightdeck:$hcrt" "$hca" >/dev/null 2>&1; then hcn=$(openssl x509 -in "$hca" -noout -text 2>/dev/null | sed -n 's/.*DNS:\([^,]*\).*/\1/p' | head -n 1) || hcn=; fi
    if [ -z "$hcn" ]; then rm -f "$hca"; echo "health check: TLS check skipped - could not take the server certificate (FD_TLS_CERT) out of the container, or it has no DNS name: look at /healthz at the server's address under that name yourself (step 8 is done)"; exit 0; fi
    hu=https://$hcn:$hn/healthz; set -- --cacert "$hca" --connect-to "$hcn:$hn:$hh:$hn"
  fi
  hc=0; h=$(curl -q --noproxy '*' -sS --max-time 5 --retry 10 --retry-connrefused --retry-delay 1 "$@" "$hu") || hc=$?
  [ -z "$hca" ] || rm -f "$hca"
  printf '%s\n' "$h"
  if [ "$hc" != 0 ]; then echo "health check: $hu did not answer (curl $hc - 7 is connection refused, 28 is a timeout, 60 and 35 are TLS) - the server is not taking requests yet: look with fdc ps -a and fdc logs flightdeck (step 8 is done - do not paste the block again)" >&2; exit 1; fi
  if ! printf '%s' "$h" | grep -q '"db_ok":true' || ! printf '%s' "$h" | grep -q '"db_locale_ok":true'; then echo 'health check: db_ok and db_locale_ok of /healthz are not true - the ledger database did not pass its gate: look with fdc logs flightdeck (step 8 is done - do not paste the block again)' >&2; exit 1; fi
  echo "health check: db_ok and db_locale_ok of /healthz are true"
)
```

It worked when the last line is "health check: … true" - the board shows the moved items. If the health check fails after
"8 done" (the block ends with a non-zero code), the server has already been started - do not paste the block again; look where
that line points. The health check follows the started server's published address and port (`FD_PUBLISH_ADDR`) and transport
(https with `FD_TLS=files` - it gives the server certificate as the CA to trust and keeps verification on). If it ends with "TLS
check skipped", the server certificate could not be taken out or has no DNS name - look at `/healthz` at the server's address
under that name yourself.

- **NUL becomes `\x00` in free text only; a NUL in an identifier or a JSON key is refused.** SQLite holds NUL bytes (0x00)
  in text columns; Postgres cannot. Step 5's dry run and move and the comparisons of steps 6 and 7 do not refuse a NUL in free
  text (text columns such as bodies and titles, and string values in JSON columns): they move it written as the four characters
  `\x00`, list the changed columns under "옮기며 바꾼 원본 칸" ("source columns changed in the move") by table · column · rule ·
  row key, and repeat the number of changed rows under the verdict line. Every changed column is kept with its original bytes
  next to the copy in `~/.flightdeck/fd-move.db.rewritten-<time>.jsonl` - that file is the authority on those original bytes,
  so do not delete it. A NUL in free text needs no hand-editing step. A NUL in an identifier column (primary key · UNIQUE · a
  column that points at another row) or in a JSON key is not changed: step 5's dry run refuses it in the pre-checks - fix that
  row in the copy and run it again. The original is left as it is. The rule and how to reverse it are in "Moving a SQLite
  ledger to Postgres" below.
- **If step 2 stops before taking anything down** (this version's network is missing; the gateway entry the running server
  trusts for its own network leaves this version's network gateway outside the switched-off file's trusted addresses; the
  transport fields of the switched-off file (`FD_TLS`, `FD_TRUSTED_PROXY` …) fail the start check; the switched-on selection file
  has lines the switched-off one lacks), nothing changed - the old server keeps running. Without the
  network, create it with the network line of setup step 1 in "Running on Postgres". For the trusted address, fix the
  `FD_TRUSTED_PROXY` list in the switched-on and the switched-off file **the same way** with the value that line names (replace
  only the old gateway entry, the others stay) - fixing only one leaves the two files with different lines, and the same step 2
  (step 7 when switching on) stops on "lines the switched-off file lacks". The running server does not reread the selection file,
  so it keeps accepting. Then paste the block again.
- **If step 3 stops** (a server container is left; no ledger; the original changed while the copy was taken; the original
  differs from the fingerprint taken with the copy), nothing changed on the Postgres side and only the old server is down
  (without `sqlite3` 3.28.0 or later it stops before step 2 and nothing changes). If it changed while the copy was taken, step 3 has already
  thrown that copy away - stop what wrote and paste again. Fix the cause and paste the block again, or start the old version
  again ("Stopped before switching on" - measure with A, then B). If the original differs from the fingerprint
  (the old server wrote to it after the copy was taken - measured by content, not by modification time), move the copy and its
  side files (`fd-move.db*`, the fingerprint `fd-move.db.source` too) to side names, then paste again - step 3 takes a new copy.
- If it stops **before step 5 leaves the marker next to the copy** (a refusal or failure in 2-5), nothing is committed (the
  import is one transaction), **with two exceptions**. If step 5's move stops with "옮겼다(N 행, 커밋했다) - 그런데 원본 옆에
  이관 표지를 남기지 못했다" ("moved (N rows, committed) - but could not leave the move marker next to the source"), it did
  commit (the source in that line is the copy given to `--from`). If step 5's move was cut off **without a result** (no error
  line and no "5 done": the process, the shell or the machine died right after the commit), you do not know whether it
  committed. No marker does not mean nothing was committed. Either way the original and the copy were only read. If it said it
  committed, **do not move again** - first leave the marker next to the copy **on this machine** with `touch
  ~/.flightdeck/fd-move.db.moved-to-postgres`, then paste the block again (with that marker the block skips 2-5 and starts at
  step 6's compare). The `touch /data/…` the move's line names is the place inside the container (`/data` is `~/.flightdeck`
  on this machine), not a place on this machine. When it stops, the block names that command again with this machine's place.
  If you do not know the result, measure the Postgres ledger's rows with A of "Stopped before switching on" before pasting
  again - pasting again by mistake does not move twice: step 4 checks that the target is empty before changing its version and
  stops with "대상이 비어 있지 않다" (the target is not empty) (the import also only takes an empty ledger), and the block points to A. For any other cause, fix it and paste the block
  again. To go back to the old version, measure first with A of "Stopped before switching on" and choose by its last line -
  not by the last "n done" line of this run (if step 4 stopped with "대상이 비어 있지 않다", an earlier run may have committed).
- If it stops **after step 5 left the marker next to the copy but before step 7 switched the selection file on** (6 or 7),
  the ledger is already in Postgres and no server has written to it yet. Fix the cause and paste the block again: it skips 2-5
  and starts at 6. The marker in the ledger's place only appears after step 6's compare matches - if the compare fails, the
  ledger's place has no marker and the old version still opens the original. To go back to the old version, see "Stopped
  before switching on".
- If it stops **after step 7 switched the selection file on** (8), pasting the block again runs step 7's compare and step 8.
  A server container being there is not enough to skip the compare: if it was only created and never ran (step 8's up
  stopped at db or migrate), it is compared; if it already ran, instead of the copy the settings that created that server and
  db (compose's config-hash label) are compared with the settings rendered now (`fdc config --hash`), and step 8 runs only
  when they are the same - if the selection file meanwhile points to another deployment name or database, step 8's up would
  create them again on another volume or database. After "8 done" do not use this block again: once the server is removed
  with `fdc down`, the ledger the server wrote to no longer matches the moved copy and step 7 stops. To start again, `fdc up
  -d --build`. The server has started writing to Postgres, so there is no way back to SQLite ("Going back after the move").
- **Which ledger it is lives only in the selection file.** The deployment name (`FD_PG_INSTANCE`: the names of the db
  container, both volumes and the network) and the database (`FD_PG_DATABASE`) go in the selection file of setup step 4, never in the
  shell: if the shell gives them, the gate of `fdc` stops before calling compose. Shell values win over the selection file,
  so running 4-6 with values given in one shell and carrying on with 8 in a new shell without them would pick another
  volume (an empty ledger). Even in a new shell, step 7 compares the ledger that file picks with the copy again before
  starting.
- **Running it again (in a new shell).** `fdc`, `fdrepos`, `fdwhere` and `srvsql` come from your shell config. Do not set
  `FDC_ENV`: the block picks the file from the selection file's state (the switched-off file before switching on, the
  switched-on file after). Once the server is down step 1 cannot read anything, so give step 1's last two lines again as they
  were: `export FD_REPOS=… FD_REPOS2=… FD_REPOS3=… FD_REPOS4=…` and `p='…' w='…'` (once the marker next to the copy is there,
  the repository mounts are enough). Running step 1 again cannot read them and clears them: give the two lines. Then paste the
  2-8 block. Without the repository mounts the block stops; step 8 starts the server with them, so give the values step 1 read.
  **Give the server token and auth mode again too** - the values step 1's `fdwhere` read into that shell are not in the new
  one, and without them step 8's `fdc up` stops (the gate of `fdc` above). Give the auth mode as the `export FD_AUTH=…` step 1
  printed, if it printed one (not when it said the selection file decides), and the token with a read line that does not show the value (in the `accounts` mode no token is needed):
  `[ "${FD_AUTH-}" = accounts ] || { printf 'FD_TOKEN: ' >&2; read -rs FD_TOKEN; echo >&2; export FD_TOKEN; }`
- After the move the original (`fd.db` and its side files) and the copy (`fd-move.db`) may stay where they are: this version
  does not open a SQLite ledger. To tidy up the original (optional), with the server down, move `fd.db`, `fd.db-wal` and
  `fd.db-shm` to other names in the same directory and make them read-only. **Neither move nor remove the marker in the
  ledger's place** - while an `fd.db` is in the ledger's place, `migrate` and the server stop without that marker. The record
  file next to the copy (`fd-move.db.rewritten-<time>.jsonl`) is the authority on the original bytes of the columns whose NUL
  was changed, so do not delete it.
- **If both ledgers have already been written to separately** (an old-version server wrote to the original after the move, for
  example), take both servers down and **delete neither ledger**. `verify --from` lists the rows that differ by primary
  key; a person decides which side to keep. There is no merge command.
- The refusals and the comparison in detail are in "Moving a SQLite ledger to Postgres" below.

**Keep the rehearsal apart from production.** The server container name (`flightdeck`) and port 7420 are fixed, so it
cannot run next to the production server on the same Docker, and with the production volume names a rehearsal's `migrate`
connects to the production ledger as the superuser: rehearse on **another Docker environment** (another machine or a VM).
Even there, give values that differ from production: the project name (`fdc -p <rehearsal>`), the home (`HOME`: `/data` is
`~/.flightdeck`), and, written in that environment's selection file, the deployment name `FD_PG_INSTANCE` (the names of the db
container, both volumes and the network) and `FD_BACKUP_HOST` (`fdc` stops if the shell gives them). Create the volumes and the
network with `docker volume create <deployment>-pgdata && docker volume create <deployment>-pgrun && docker network create
<deployment>-net`, and empty them afterwards with `fdc -p <rehearsal> down`, then `docker volume rm <deployment>-pgdata
<deployment>-pgrun` and `docker network rm <deployment>-net`. ★ **Never remove `flightdeck-pgdata`, `flightdeck-pgrun` or
`flightdeck-net`**: that is the production ledger and network. Check the names once more with `docker volume ls` and
`docker network ls` before removing anything.

#### Stopped before switching on

For when the upgrade stopped before step 7 switched the selection file on, and you are deciding whether to go on or back to
the old version (SQLite) (if step 2 stopped before taking the old server down, nothing changed and this is not needed). While
the selection file is off this version's server never starts, so no server has written to the Postgres ledger - that is why
going back to the old version is still possible. But this version's compose cannot start on SQLite: remove both markers (in the
ledger's place and next to the copy) and start with the compose of **the old version's directory** (the `w` step 1 read - the old version's installed
plugin or checkout, or, if that is gone, a checkout at the ledger's version - the same as `o` at the head of the upgrade). That
directory must be at the ledger's version - B checks it with `fdsamever` and stops before changing anything when it is not
(another version's migrate raises the original).
**Do not choose from the markers or the last line alone**: the import writes the marker next to the copy **after** it commits,
so it may have committed without one, and the last "n done" line of this run does not know whether an earlier run committed
(if step 4 stopped with "대상이 비어 있지 않다", that was an earlier run's doing). Going back to the old version and writing
there then would split the two ledgers (a new move would also stop with "not empty"). So always measure with A with both
servers down, and choose by A's last line. Run it where the upgrade ran (the root of the repository or of this version's
installed plugin).

```bash
( set -eu
  : 'A. Measure - this changes no ledger, marker or selection file. Check that the selection file is off and that neither
     server runs, build the image of this version, and measure whether the Postgres ledger has ledger rows or the move record
     with the same judgement as step 4 (it does not change the version). The move of step 5 leaves the move record in the version
     table when it commits - it is there even after moving a copy with no rows, so the commit is measured by it, not by row
     counts. If either is there, compare it with the moved copy - in the comparison table,
     the target rows are the rows of the Postgres ledger. The one last line ("A done: …") is the verdict.'
  on=/etc/flightdeck/compose.env; d=$HOME/.flightdeck
  unset FDC_ENV
  if grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on"; then echo 'the selection file layers the Postgres overlay (it is on) - this is not the branch for it ("Going back after the move")' >&2; exit 1; fi
  export FDC_ENV="$on.off"; [ -f "$FDC_ENV" ]
  up=$(docker ps -q --filter label=com.docker.compose.service=flightdeck)
  if [ -n "$up" ]; then echo 'a server is running - take it down in its project, then measure again' >&2; exit 1; fi
  if [ -e "$d/fd-move.db.moved-to-postgres" ]; then cm=there; else cm=missing; fi
  fdc build
  if fdc run --rm migrate migrate --to 22 --require-empty --dry-run; then
    if [ "$cm" = missing ]; then echo 'A done: before the commit - the Postgres ledger has neither ledger rows nor the move record'; else echo 'A done: stop - the copy marker is there but the Postgres ledger has neither ledger rows nor the move record (the selection file picks a ledger that is not the moved one)'; fi
  elif [ ! -e "$d/fd-move.db" ]; then echo 'A done: stop - the Postgres ledger is not empty or could not be measured (line above), and there is no copy (fd-move.db) to compare'
  elif fdc run --rm --no-deps migrate migrate verify --from /data/fd-move.db; then echo "A done: moved - matches the copy (copy marker $cm)"
  else echo 'A done: no match with the copy, or not measured - with a comparison table above, stop; without one, fix that cause and run A again'; fi
)
```

| A's last line | Meaning | Choose |
|---|---|---|
| "A done: before the commit" | step 5's move did not commit (it never ran, or stopped before committing) - the Postgres ledger has neither ledger rows nor the move record | to go on, fix the cause and paste the upgrade's 2-8 block again; to go back, B |
| "A done: moved - matches the copy (copy marker there)" | moved, and nothing wrote to either side since | to go on, paste the block again (it starts at 6); to go back, B |
| "A done: moved - matches the copy (copy marker missing)" | moved (committed) but the marker was not left | to go on, `touch ~/.flightdeck/fd-move.db.moved-to-postgres`, then paste the block again (do not move again); to go back, B |
| "A done: stop - …" | the copy marker and the Postgres ledger disagree, or there are rows or the move record but no copy to compare | **Stop.** Delete neither ledger; a person decides |
| "A done: no match with the copy, or not measured" with a comparison table above | something wrote to one side separately | **Stop.** Delete neither ledger. Look at the rows that differ (primary keys) in the table; a person decides |
| "A done: no match with the copy, or not measured" without a table, or it stopped without a last line | not measured (connection, image, version, side files) | fix the cause above and run A again |

**A move that stopped with the block of the old version** (the ledger's place has the marker but there is no copy marker - the old
version's block moved the original without a copy) does not go on with this version's block - the block stops before step 2,
pointing here. The comparison and the import only take a ledger at the import version (22), and the old version's block moves
the original in the ledger's place and leaves the marker next to it. Finish with that version's block in the old directory, or
go back with that version's copy of this section, and then update to this version. If only the Postgres ledger has been raised
to this version and the marker held the original back on the old version, no version's block can go on - **stop.** Delete
neither ledger; a person decides.

Run B only when A's last line is "before the commit" or "moved - matches the copy" (the table's "to go back, B"). Starting the
server (`fdc up`) needs the server token and auth mode, and step 1's last two lines (repository mounts, `p`, `w`), in the
shell - in a new shell, give them as in "Running it again (in a new shell)". It first checks that the old version's directory
(`w`) is at the ledger's version (`fdsamever` - when it is not, it stops without changing anything), takes this directory's
Postgres layer (`db` and the one-shots) down, removes both markers (no server ever wrote to the Postgres ledger, and it matches
the copy or is empty - the original is still at the old version), and starts in the old version's directory. The selection
file stays off. The marker next to the copy goes too: once the old version writes to the original again the copy is stale, and
with that marker left a later upgrade block would skip 2 (taking the old server down) to 5. The `up` in the old directory
builds with `--build` - the image step 4 and A built from this version holds the same fixed name (`flightdeck:local`), so
without it even the old directory starts this version's image (which does not open a SQLite ledger). `--build` builds it again
from the old version's source. With `FD_TLS=proxy`, measure the trusted address again after starting - the down of step 2 removed
the old version's default network, so starting again may make a new network (a new gateway), and if the trusted address in the
selection file was fixed to this version's network gateway before step 2, it differs from the old version's network: measure with
the lines of "Moving to the accounts stage", fix that entry in the switched-on selection file (`/etc/flightdeck/compose.env`) and
start again from the same directory (until it is fixed every request through the proxy gets 403).

```bash
( set -eu
  : 'B. Go back to the old version (SQLite) - take the Postgres layer of this directory down, remove both markers, and
     start in the directory of the old version.'
  on=/etc/flightdeck/compose.env
  unset FDC_ENV
  if grep -qs '^COMPOSE_FILE=.*compose\.postgres\.yaml' "$on"; then echo 'the selection file layers the Postgres overlay (it is on) - this is not the branch for it ("Going back after the move")' >&2; exit 1; fi
  : "${FD_REPOS:?give again the repository mount line from the upgrade step 1}" "${p:?give again the p and w line from the upgrade step 1}" "${w:?give again the p and w line from the upgrade step 1}"
  fdsamever "$w" || exit 1
  export FDC_ENV="$on.off"; [ -f "$FDC_ENV" ]
  fdc down
  unset FDC_ENV
  rm -f "$HOME/.flightdeck/fd.db.moved-to-postgres" "$HOME/.flightdeck/fd-move.db.moved-to-postgres"
  (cd "$w" && fdc -p "$p" up -d --build)
  (cd "$w" && fdc -p "$p" ps -a)
  echo "B done: running on the old version (SQLite ledger)"
)
```

- The Postgres ledger (the volume) and the moved copy (`fd-move.db` with its record files) stay. To upgrade again later,
  move the copy and its side files to side names and empty the Postgres ledger (create the volume again) first - the import
  only takes an empty target, and step 3 does not take a copy that is already there again (if the old server wrote to the
  original since, the original differs from the fingerprint next to the copy and step 3 stops).

#### Going back after the move

This version has no procedure that goes back to SQLite. **Removing the marker after writing to Postgres and going back to the
old SQLite ledger is not recovery** - it loses the items, claims and judgments written in Postgres after the move, and this
version does not open a SQLite ledger (the ledger gate stops it). Before the server writes to Postgres (before the upgrade
switched the selection file on), go back to the old version with "Stopped before switching on" above. After the move:

- **Recovery happens inside Postgres.** If an upgrade breaks and the server does not start, `fdc run --rm --no-deps migrate
  migrate --rollback` picks the pre-upgrade dump (`fd-<ledger>-from<version>-<time>.dump`) and prints a restore script (it
  does not overwrite the live database - stop the server, and a person runs it). For any other accident, restore the whole
  database from a daily dump (the restore in "Daily dumps of a Postgres ledger"). After going back to a dump from before
  version 29 and raising again, notification numbers start from 1 again - drop the old numbers you saw before the restore
  (`fd inbox ack <number>`, the # on screen), since they would hit new notifications. Going back to a version 31 dump can hand out
  delivery-try numbers again too - `fd agent` matches its records by notification, round, session and the time the notification
  was made, not by the number alone, so it does not swallow a new try under an old record, and the server matches those four in a report against the ledger row too,
  so an old result from before the dump does not close a new try (it may ring twice, never zero times).
- **Going back to the old plugin version** opens the same Postgres ledger: in the old version's directory
  (the installed plugin), `fdc up -d --build` with the same selection file. If that directory's `compose.yaml` has no fixed-name
  network (`<deployment name>-net` - a build from before that network), that build joins the version directory's default network
  (`<that build's compose project>_default` - the project name is the version directory name without its dots), so the gateway
  changes. With `FD_TLS=proxy` and an entry for the current network's gateway in the trusted addresses (`FD_TRUSTED_PROXY`), fix
  it **before `fdc up`**: in that directory ask with `fdc run --rm --build --no-deps migrate selfcheck` whether that build opens
  this ledger (that build's `compose run` makes the default network - it stays even when the check stops), measure the IPv4
  gateway with `docker network inspect "$(basename "$PWD" | tr -d .)_default" -f '{{range .IPAM.Config}}{{println .Gateway}}{{end}}' | grep -v -e : -e '^$'`,
  replace only the current gateway entry in the selection file's `FD_TRUSTED_PROXY` list with that value as `/32` (the other
  entries stay), then start it. Measuring again with the lines of "Moving to the accounts stage" after starting and fixing then
  is the recovery for when this order was missed (until it is fixed every request through the proxy gets 403). The selection file's
  `COMPOSE_FILE=compose.yaml:compose.postgres.yaml` line layers the old version's override and picks the Postgres layout, so do
  not remove that line (setup step 4 of "Running on Postgres"). The old version only opens ledger versions it knows - if this
  version has raised the ledger past that, the old version's `migrate` stops with "the database version is higher than this
  version knows". Of the versions above the import version, versions 23 - 37 change no existing records - version 23 is one index, version
  24 is the two new tables for subproject definitions and their revision history, version 25 is three NULL columns on
  existing tables (an item's subproject pin, and the two pin counts on a definition-removal revision) and their partial
  index, version 26 is two NULL columns on sessions (the launch place, and whether a person opened the session), version 27
  is two NULL columns on items (the parent's project and parent item) and their partial index, version 28 is the two new tables
  for the server board's saved views and tab positions, version 29 is the two new tables of the board notification ledger
  (notifications and their receiving accounts), version 30 is three NULL columns on sessions (the launch record - when, where,
  and whether a person opened it) and their partial index, version 31 is the three new tables of the session doorbell (device
  occupancy, device session observations, notification delivery tries), version 32 is the two new tables of attachments
  (attachments and attachment references), version 33 is the four new tables of device observations (observation, worktrees,
  issued questions, answers), version 34 is one new table of server secrets (the tail of the board mount name), version 35 is three
  NULL columns on existing tables (the asking-conversation binding - the conversation that dispatched a card, the turn a notification was
  given in, the conversation an attempt chose), version 36 is one new table of conversation sightings (the input for whether the asking
  conversation is alive), version 37 is one index on sessions (finding sessions by conversation). Version 38 drops the retired local
  board's session receiver table (`session_inbox`) - only its rows (a receiver observation that changes every time a session comes up
  again) are deliberately dropped, and no other record changes. Before dropping it locks that table and checks it has the shape the baseline
  made (columns, constraints, indexes, owner) and that nothing outside the baseline is tied to it as an automatically dropped
  dependent (a sequence `OWNED BY` one of its columns, a trigger, extended statistics - a `DROP` without `CASCADE` drops those
  too); a different table under the same name, or a table with such a dependent, is kept with its rows and the version is not
  raised. Lower in this order: (1) stop this version's server and make sure it stopped (`fdc stop flightdeck`), so no
  subproject write crosses the lowering. With a live server, its
  writes wait behind the global write lock the runner holds and fail at the lock timeout (`lock_timeout`), its reads of the
  tables being lowered can hold off the lowering's exclusive lock (ACCESS EXCLUSIVE) until the lowering also stops at the
  timeout, and after the lowering that server fails looking for the dropped tables and columns. (2) With a runner that knows
  version 38 (this version's directory) run `fdc run --rm --no-deps migrate migrate --to N` - N is 37 for an old version that
  knows 37, 36 for one that knows 36, 35 for one that knows 35, 34 for one that knows 34, 33 for one that knows 33, 32 for one that knows 32, 31 for one that knows 31, 30 for one that knows 30, 29 for one that knows 29, 28 for one that knows 28, 27 for one that knows 27, 26 for one that knows 26, 25 for one that knows 25, 24 for one that knows 24, 23 for one that knows 23, 22 for one that only knows 22. Lowering several versions is one transaction - whichever
  version stops it, nothing changes. (3) Start the old version's server that matches. Lowering version 38 brings the receiver
  table back as an empty table with the same definition and privileges - the dropped rows do not return, and the 0.103 hooks write
  them again on the next prompt. If the ledger schema already has something with that name it stops without changing anything. A
  version 37 binary does not open a version 38 ledger. Lowering version 37 only drops
  the index. Lowering version 36 first clears the conversation sightings table in the same transaction - it is a shadow of signals and
  device observations, so the next sightings fill it again once raised (an empty table is the open side of the asker gate). A version 35
  binary does not open a version 36 ledger. Lowering version 35 first clears the three
  asking-conversation binding columns in the same transaction - they are hints decided at write time, so once cleared they are built from
  current values as before this version, and only the bindings made in between are lost (the parent conversation a card was dispatched from
  before a `/clear`, stopping a stale answer's doorbell after asking again, the conversation an attempt chose). A version 34 binary does not
  open a version 35 ledger. Lowering version 34 first clears the server secret table in the same transaction - when the server starts again
  a new mount name stands and people log in again at the new board address. A version 33 binary does not open a version 34 ledger.
  Lowering version 33 first clears the four
  observation tables in the same transaction - they are a shadow each device collects and uploads, and after raising the version again the next
  observations fill them. A version 32 binary does not open a version 33 ledger. Version 32 is lowered only while both attachment tables are
  empty - once any attachment was uploaded it stops without changing anything and the refusal names the dump way back (there is
  no path that deletes only the attachment rows). Lowering leaves the attachment bytes on disk alone. A version 31 binary does
  not open a version 32 ledger. Lowering version 31 first clears the two
  tables of device occupancy and device session observations in the same transaction - they are a 120-second observation, and
  after raising again the next list from `fd agent` (every 60 seconds) fills them back. The delivery-try table is lowered only
  while it is empty and **no try number was ever issued** - once the ledger's doorbell has rung even once it stops without
  changing anything and the refusal names the dump way back (each device's `fd agent` keys its records on try numbers). A version
  30 binary does not open a version 31 ledger. Lowering version 30 first clears the three
  launch-record columns in the same transaction - they are a 24-hour observation, so all that is lost is who would receive an
  "ask" card in that window, and after raising again the next SessionStart writes them back. Lowering version 29 only works
  while both notification tables are empty and **no notification number was ever issued** - even if deleting cards removed every
  notification, it stops once a number was issued (lowering and raising again would hand out the same numbers, so an old
  `fd inbox ack <number>` would hit a new notification). The refusal names the dump way back. Version 28 and 29 binaries do not
  open a version 30 ledger. Lowering version 28 only works while both
  view tables are empty - if any view is saved it stops without changing anything (they are not cleared automatically) and the
  refusal names the dump way back. A version 27 binary does not open a version 28 ledger either. Only the owner deletes a personal
  view and there is no admin path that clears them, so once a view is saved the way back is `--rollback` to the version 27 dump
  taken before the upgrade (dump location `FD_BACKUP_DIR` · `--backup-dir`, losing the writes after that dump - first check that the
  restored copy's `MAX(version)` is `27`). If no view was ever saved, lower 28→27 with (1)-(3) above. After upgrading to 28, stop writes
  from any old (27) server - it does not know the view tables and its project delete rolls back on them. Lowering version 27 only works while both parent columns are
  empty - if any card still has a parent it stops without changing anything. A version 26 binary does **not open** a version
  27 ledger ("the database version is higher than this version knows"), so there is no way to start the old server without
  lowering. There are only two ways back. One is lowering, with one step in front of (1)-(3) above: (i) **while the
  version 27 server is still running**, detach each child card with `fd parent <item> --none` (closed cards too - the server
  takes this command, so do it before stopping the server; it assumes an fd version that has this command and an account device
  token (`fd login`) - on a ledger run with the shared token or without auth, set up an account device first; for a card of
  another project add `--project <p>`) (ii) stop that
  server ((1) above) (iii) lower 27→26 ((2) above, N is 26) (iv) start the old server ((3) above). The other is restoring a
  version 26 dump taken **before** the upgrade (the pre-upgrade dump, or a daily dump taken before the upgrade) - losing the
  writes after that dump. A version 27 dump of the same database also passes the restore's checks (database name, rows,
  privileges), so measure the restored copy's version **before** starting the old server:
  `sql -d "<DB>" -Atc 'SELECT MAX(version) FROM public.schema_version'` must print `26` - otherwise do not start the old
  server. It also stops if an index or constraint this version did not create hangs
  on the parent columns, or if the index `item_by_parent` is not the shape this version created (column order, partial
  condition). Lowering version 26 only works while both session columns are
  empty - once a session was opened through this version's fd hook they hold values and it stops without changing anything
  (a closed session's observation cannot be recovered, so they are not cleared automatically). Then stay on this version or
  `--rollback` to the pre-upgrade dump. Lowering version 25 only works while
  all three columns are empty - if a card is left pinned to a subproject, or a definition removal ever actually released
  pins (that removal revision row keeps the count it released, and it is append-only so it cannot be deleted - removing a name
  nobody was pinned to keeps no count), it stops without changing anything. Unpin each card with
  `fd project sub pin <item> --auto` (closed cards too). It also stops if an index, constraint or view this version did not
  create hangs on those columns (dropping the column would make Postgres silently drop it too - remove it first), and if an
  index or constraint has this version's name but a different shape (table, columns, condition) - it is not dropped by name
  alone. Lowering version 24 only works
  while both tables are empty - once a subproject was changed (even an ack with no definition) there are revision rows and it
  stops without changing anything. Then stay on this version, or `--rollback` to the pre-upgrade dump (losing the writes after
  that dump).
- **Upgrades run whenever the ledger was moved.** The rollback window of older versions (for 72 hours after the move, it held
  back every migration that did more than add indexes) and `--allow-in-rollback-window` are gone in this version. Before the
  dump, an upgrade looks for rows over the index key limit and, if there are any, stops with their coordinates and leaves the ledger at its current version
  (the same limit as the pre-checks in "Moving a SQLite ledger to Postgres" below). Do not fix those rows - it is an
  append-only audit ledger, and cutting a value makes it differ from the SQLite source and the dumps. Report the coordinates
  in an issue.
- `fd migrate --to N` (N below the current version) only lowers steps that just add indexes, new tables outside the
  import, or NULL columns on existing tables: it drops those and the version row and keeps every record. New tables are
  dropped only when all of them are empty, new columns only when they are all NULL and nothing the step did not create hangs
  on them (it locks the tables and measures again first) - if anything is in the way it gives the reason for each step,
  refuses and changes nothing. Lowering several versions is one transaction, so a drop that fails leaves the starting version
  as it was. Below a step that changed tables or columns it also refuses and changes nothing. The one exception is version 38
  (the step that dropped the retired receiver table `session_inbox`): lowering it brings that table back only as an empty table
  with the same definition and grants - the dropped rows do not come back.
  `--rollback`, which overwrites with the pre-upgrade dump, loses the writes after that dump - do not use it just to lower
  the version.

### Daily dumps of a Postgres ledger

The `db-backup` service writes a `pg_dump -Fc` once a day to `$FD_BACKUP_HOST/daily/<db>/fd-daily-<UTC>.dump` and keeps the
newest 14. It runs on a deployment that has finished the preparation of "Running on Postgres". It rotates only after a dump succeeds,
and only one run works in a database's directory at a time. The container turns unhealthy when the newest dump is older
than the interval plus two checks plus the deadline (26h30m by default).

`fdc run --rm --no-deps db-backup config` prints the settings on one line. `once` takes one dump by hand (0 = dumped, or not
due yet; 1 = failed; 3 = another run is working in the same directory, nothing done).

**Restore** - in the `migrate` service (superuser over the socket; the dumps are visible under `/backups`). `sql`, `srvsql`
and `nodump` are the admin commands from "Running on Postgres". Go on only after a step prints its last line. First stop the server and the daily dump, which drops the
connections to the database you are restoring.

```bash
fdc stop flightdeck db-backup && nodump && echo "stopped"
```

1. Read from the dump which database it restores and compare it with `FD_PG_DATABASE`. `--create` makes the database under
   **the name written in the dump**, not the current `FD_PG_DATABASE`; if they differ, the server does not see the restored
   database. **If they differ, stop**: a person decides which name to use (whether to change `FD_PG_DATABASE` and the pgpass
   lines to the dump's name). Fill in the placeholders of `f` below with the dump to restore.

   ```bash
   f='/backups/daily/<db dir>/fd-daily-<UTC>.dump'
   fdc run --rm --no-deps --entrypoint sh migrate -c 'd=$(pg_restore -l "$1" | sed -n "s/^; *dbname: //p")
     echo "dump database: $d, FD_PG_DATABASE: $PGDATABASE"; [ -n "$d" ] && [ "$d" = "$PGDATABASE" ]' sh "$f" && echo "1 done: same name"
   ```

   If a database by that name exists, do not drop it; **rename it and keep it** (`<db>` is the name read above):
   `sql -d postgres -c 'ALTER DATABASE "<db>" RENAME TO "<db>_before_restore"'`. Drop the old one after the check in step 4.
2. Roles are cluster-wide, so they are not in the dump. Restoring into the same volume (`flightdeck-pgdata`), they already
   exist. If the volume itself is gone, create a new one, run `fdc up -d --build db-roles` to create the group roles, the login
   accounts and an empty ledger, then begin with the rename in step 1.
3. Restore the whole database. `--create` also restores the database-level privileges (`TEMPORARY` revoked from PUBLIC);
   restoring into a database created beforehand loses that.

   ```bash
   fdc run --rm --no-deps --entrypoint pg_restore migrate -d postgres --create --exit-on-error "$f" && echo "3 done: restored"
   ```

4. Check the accounts again (`db-roles`), then connect **as the server account to the server's ledger** (`srvsql`: the
   server's own `FD_DB`) and check that it is the restored ledger. If the database the server connects to is the renamed old
   one (the same oid), the tables are not readable (the membership), there are no items, or `TEMPORARY` remains, it stops
   with an error and a nonzero exit (`ON_ERROR_STOP`; a deliberate division by zero). Check by eye on the first line that
   the last event is just before the time in the dump's name.

   ```bash
   fdc up -d --build db-roles && [ "$(docker wait "$(fdc ps -aq db-roles)")" = 0 ] && srvsql <<'SQL' && echo "4 done: it is the restored ledger"
   SELECT current_database() AS ledger, d.oid, o.oid AS old_oid, (SELECT count(*) FROM item) AS items,
          (SELECT count(*) FROM judgment) AS judgments, (SELECT max(at) FROM event) AS last_event
     FROM pg_database d LEFT JOIN pg_database o ON o.datname = d.datname || '_before_restore' WHERE d.datname = current_database();
   SELECT 1 / (d.oid IS DISTINCT FROM o.oid)::int AS new_database
     FROM pg_database d LEFT JOIN pg_database o ON o.datname = d.datname || '_before_restore' WHERE d.datname = current_database();
   SELECT 1 / (count(*) > 0)::int AS has_items FROM item;
   SELECT 1 / (NOT has_database_privilege(current_database(), 'TEMPORARY'))::int AS no_temp_privilege;
   SQL
   ```

5. Start again with `fdc up -d --build`. Drop the renamed old database once the check is done
   (`sql -d postgres -c 'DROP DATABASE "<db>_before_restore"'`).

### Moving a SQLite ledger to Postgres

In a compose deployment, move with "Upgrade: SQLite ledger to Postgres" above. This section covers what the commands
themselves do and refuse; `<URL>` below connects as the superuser or a member of `fd_owner` (in the compose `migrate` service
`FD_DB` is that URL, so leave out `--db`).

`fd migrate import-sqlite` moves a ledger at the import version (22 - the version whose tables and columns match the last
SQLite version) into an **empty** Postgres ledger in one
transaction. Inside that transaction it then compares the two ledgers and does not commit on any mismatch.
`fd migrate verify` runs only that comparison again (it writes nothing). The comparison covers, per table, the row count and
a fingerprint over every column, plus the identity sequences (the next number must exceed the highest number the source
ever issued); mismatched rows are listed by primary key. Exit codes: 0 = moved · matched, 1 = refused · mismatch · failure,
2 = usage.

```bash
: '1. Stop the server that writes the source and take a consistent copy with VACUUM INTO (step 3 of the compose
   upgrade does the same). Do not copy it with cp (see below).'
sqlite3 fd.db "VACUUM INTO 'fd-copy.db'"
: '2. Lay the target database up to the import version (the baseline and the steps above it), stopping at 22.
   --require-empty stops without changing the version when the target has rows or issued sequence numbers (another
   ledger is picked, or an earlier run moved).'
fd migrate --db <URL> --to 22 --require-empty
: '3. Dry run: runs the same transaction as the real import to the end and rolls it back instead of committing.'
fd migrate import-sqlite --from fd-copy.db --db <URL> --dry-run
: '4. Move. On success it prints the comparison table and the number of rows moved.'
fd migrate import-sqlite --from fd-copy.db --db <URL>
: '5. (Optional) compare again before starting the server on the new ledger. Once the server writes, they differ.'
fd migrate verify --from fd-copy.db --db <URL>
```

- Do not take the copy with `cp fd.db`. The SQLite ledger runs in WAL mode, so a commit lives only in `fd.db-wal` until it
  is checkpointed into the main file, and a `cp` copy loses it. The import and the comparison then both read the same copy
  and both say it matches; nothing reports the loss. `VACUUM INTO` (or `sqlite3 fd.db ".backup fd-copy.db"`) takes a
  consistent copy that includes the -wal.
- The source is opened read-only. If the `-wal` next to it holds any bytes (the server still runs, or it stopped abnormally
  before a checkpoint), the import refuses. Stop the server and run it again; if the bytes remain, take a copy with the
  `VACUUM INTO` above and pass that.
- The account must be a superuser or a member of `fd_owner`. The import restarts each sequence above the source's highest
  number (a deleted top number is never issued again), which only the owner role may do. Connected as the app role, the
  dry run refuses just as the real import does.
- Run `fd migrate verify` with the same account. The app role has no privilege (SELECT) to read the identity sequences, so
  it cannot compare them.
- A source older than version 22 is refused. First upgrade only the copy with the fd of the last SQLite version (tag
  `sqlite-last`) (`fd migrate --db <copy>` - "The ledger must be at the import version (22)" in "Upgrade: SQLite ledger to
  Postgres" above). This version does not open a SQLite ledger. The range comes from one place in the code (the steps that only add indexes), and the import and the comparison
  both use it. It is one version (22) now - steps 022, 021 and 020 below it do more than add an index.
- Above the comparison table the report prints the source's owner attribution: whether the owner account (`owner`) exists,
  and per actor column (the account of machines and sessions, the author of items, judgments and revisions, the channel of
  judgments) how many rows are empty. It is not part of the verdict - this version's writes do not fill the actor columns
  yet, so rows written after the upgrade leave them empty.
- A source whose tables or columns differ from the import version (a hand-edited ledger) is refused.
- A target with even one row in a business table is refused, as is one whose identity sequence has ever issued a number
  (even after the rows were deleted), one not at the import version (22), or one that fails the locale gate. When the target
  is at a version with tables outside the import (24 and up - subproject definitions and revision history), those tables are not in
  the SQLite source and are not moved - they are only checked to exist and be empty, and a missing or non-empty one is refused
  with that table's name (a server already wrote that ledger). When the target is at a version that added columns outside
  the import to existing tables (25 - an item's subproject pin, the pin counts of a definition-removal revision; 26 - a
  session's launch place `launch_rel` and whether a person opened it `attended`; 27 - an item's parent `parent_project` ·
  `parent_id`), those columns are not in the source either and are not moved - they are only checked to keep the shape the
  step created (type, nullable, no default, that one CHECK, none on `attended` or the parent columns) and to be all NULL, and otherwise the column and what differs are named and it is
  refused. The compare does the same.
- When the target is at version 38 or later (the version that dropped the retired local board's session receiver table
  `session_inbox`), that source table is neither moved nor compared - the comparison table records it as "의도적 누락" (intentionally
  left out) with the source table's row count (one log line too), and it does not count toward the verdict. The values of that
  source table are not checked either - a pre-check finding or rewritten cell in that table alone is not reported, not written
  to the rewrite record and does not block the import (a target at version 37 or lower refuses it). If such a target has a
  relation under that name again (a ledger someone recreated it in), the dry run, the real import, the compare and
  `fd migrate --require-empty` (with its `--dry-run`) all refuse with the same reason and leave that relation and its rows
  alone. A target at versions 22 - 37 moves and compares that table as before.
- If any connection other than this run is attached to the target database (a server, psql, ...), the dry run and the real
  import both refuse and list each remaining connection's pid · role · application_name. Some writes of an attached server
  (observation records) do not take the migration lock and would interleave with the moving transaction.
- Pre-checks: broken UTF-8 in text columns, broken JSON in JSON columns (a JSON column with a raw NUL byte inside a string
  is not a JSON document either and lands here) and JSON with a lone surrogate, a NUL in an identifier column and U+0000 in
  a JSON key (below), a storage type that does not match the column, NULL primary keys, primary key · UNIQUE columns that collide once moved (below), foreign keys pointing at missing rows, and text over the limit of an index key column
  (event's project 2048 bytes, kind 512 bytes - the Postgres B-tree cannot take that row). If anything hits, nothing is
  written and each hit is listed by table · column · reason · primary key. Fix those rows in the copy and run it again. Rows
  over the key limit are the exception: do not fix them - they belong to the append-only audit ledger (event), and cutting a
  value makes it differ from the source. Report the coordinates in an issue. `fd migrate verify` does not report a match for
  a source that fails the pre-checks either (except the key limit - the comparison checks the original values already in
  both ledgers).
- New values cannot pass the same limit: the server refuses a project over 2048 bytes or a kind over 512 bytes with a 400
  (`key_too_long`) on both engines.
- **NUL becomes `\x00` in free text only; a NUL in an identifier or a JSON key is refused.** Postgres text cannot hold a
  NUL byte (0x00), and jsonb refuses a document with U+0000 (`\u0000`) in a string. Free text (text columns that are not
  identifier columns, and string values in JSON columns) is not refused; it is moved with the rule below. The rule works on
  one string at a time and can be reversed.
  - Identifier places are not changed; the pre-checks refuse them: a NUL in an identifier column (primary key and UNIQUE
    columns, and columns that name another row whether or not a foreign key backs them - project, `*_id`, `dep_*` and so
    on), and U+0000 in a JSON key (the key's JSON Pointer follows the row key). A changed name could equal another name
    that always held the four characters `\x00`: primary key · UNIQUE would collide, a row pointing at that name would point
    at another row (nothing catches that at commit for a reference column without a foreign key), or two keys of one
    document would become one. Identifiers are short names the server or a person picks, so fix them in the copy.
  - Text columns: in a value that holds a NUL, each NUL becomes the four characters `\x00`, and a run of backslashes directly
    followed by a NUL or by `x00` is doubled - a `\x00` notation already in the same value becomes `\\x00` and stays
    apart from the NUL positions. Every other byte (including other notations such as `\n` or `\x1f`) and every value
    without a NUL is left byte for byte.
  - JSON columns: the document is not decoded and written again. Only the string values that hold U+0000 are
    fixed, in place within their original bytes - `\u0000` becomes `\\x00` (which decodes to the four characters `\x00`),
    and within that string a run of backslashes (`\\` or `\u005c`) directly followed by U+0000 or by `x00` is doubled.
    Strings without U+0000 keep their original bytes even in the same document (their `\x00` notations too), as do numbers,
    whitespace, order and other escapes (`\u00e9`, `\/`).
  - JSON with a lone surrogate (an unpaired `\ud800`-`\udfff`) is refused by the pre-checks (the string's JSON Pointer
    follows the row key). jsonb does not take it, and decoding and writing it again turns it into U+FFFD, merging two
    different keys into one.
  - Reversing: in a changed string (the whole value for a text column), a run of backslashes directly before `x00` that is
    odd (2k+1) was k backslashes + NUL, and one that is even (2k) was k backslashes + `x00`. Everything else is unchanged.
    The record file below says which columns and strings were changed - the values in the moved ledger alone cannot tell a
    changed column from one that always held the four characters `\x00`.
  - **The record of changed columns.** Before it commits, the move writes `<source>.rewritten-<time>.jsonl` next to the
    source: one JSON line per changed column with `table`, `key` (the row's primary key columns → moved values, never cut;
    the secret key columns `web_session.id_hash` and `device_code.code_hash` carry `sha256:` and the value's whole sha256
    (64 characters) instead of the value, and the row is the one where `encode(sha256(convert_to(id_hash, 'UTF8')), 'hex')`
    in Postgres equals what follows - the row coordinates on screen and in errors carry only the first 12 of them),
    `column`, `rule` (the rule in the screen report), `paths` (for a JSON column, where the fixed string values are - a list
    of RFC 6901 JSON Pointers with the original document's keys; absent for text columns) and `original` (the column's bytes as read from the source, base64). There is no limit on the number of lines.
    **That file is the authority on the original bytes of those columns** - do not delete it; keep it with the source copy.
    If the file cannot be written, the move does not commit (nothing is moved). The moved marker
    (`<source>.moved-to-postgres`) names it under `rewritten`, and so does the line below "옮겼다". A dry run and the
    comparison write no record.
  - Nothing is changed silently: the dry run, the move and `fd migrate verify` list the changed columns under "옮기며 바꾼
    원본 칸" by table · column · rule · count · row key (the first 20 per group, shortened - the record file has them all)
    and repeat the number of changed rows under the verdict line. The comparison applies the same rule to the source values,
    so changed rows match. Target values are compared without conversion; broken UTF-8, a NUL in a text column, a storage
    type that does not match the column, or broken JSON in the target is flagged by the target value check.
  - If primary key · UNIQUE columns become equal to another row's once moved (one key sits in a text column as a BLOB and
    another is text with the same bytes), the pre-checks refuse the colliding row by table · column set · row key - before
    the target would refuse it at commit. A partial index (one live hold, and so on) is checked only among the rows inside
    its condition. A NUL cannot cause a collision - those columns are identifier columns, so their NUL is refused above.
- **Text the server writes after the switch follows the same rule.** On both engines, a NUL in free text bound for the
  ledger (titles, bodies, reasons, labels: text people write; for text the server joins, such as a judgment body made of the
  actor and the reason, the whole joined text) becomes `\x00` just before it is stored, byte for byte what moving a SQLite
  ledger holding the same text produces. It does not matter where the write comes from (MCP · CLI · hooks · screen
  forms, and `fd import --apply` · `--judgments`, which do not go through REST). A NUL in a name place (ids, kinds, states,
  paths, JSON keys, the URL, the `Idempotency-Key` header), a lone surrogate and broken UTF-8 are refused with 400
  (`nul_refused` · `lone_surrogate` · `bad_utf8`) and nothing is written. From the dry run on, `fd import` lists such
  records as refused and `--judgments` refuses the whole rewrite (it checks each line of the ledger files before decoding
  it). Length limits and responses use the text as sent. Removing a label removes the value that is in the ledger as it
  is first: when an item that an earlier server wrote to a SQLite ledger holds both a NUL label and a label made of the four characters
  `\x00`, only the one named goes. Each rewritten cell that reached the ledger (not a zero-row update, not a savepoint that
  was rolled back) leaves one server log line after the commit with the table, the column and the row coordinates (not
  the text).
- The move marker (`<source>.moved-to-postgres`) is left next to the file given to `--from` - next to the copy, if you moved a
  copy. In the ledger's place (next to `fd.db`) leave it by hand after comparing the two ledgers separately (`verify`), as step 6
  of the upgrade does - with an `fd.db` and no marker in the ledger's place, the Postgres ledger's `migrate` and server stop.
- After moving and leaving the moved marker, the import moves the source's pre-upgrade copies (`<source>.bak-*`, with their
  side files) into a new directory `<source>.pre-import-<time>.bak/` (it does not delete them). That file is no longer the
  ledger, and those copies are not copies of whatever ledger is put there later. A dry run, a refusal, or a failure moves
  nothing.
- Refusals the pre-checks cannot see (a CHECK on the target, the index entry size of columns outside those limits, privileges) hit the dry run exactly
  as they hit the real import. The dry run also holds the migration locks as the real import does.

### Running from published images

The two server images (`flightdeck`, `flightdeck-pg`) can also be pulled from a registry instead of built from source. The repository
workflow (`.github/workflows/image.yml`) pushes them, every time a new version lands on main, to
`ghcr.io/<repository owner, lowercase>/flightdeck` and `…/flightdeck-pg` under one tag: that version (`version` in
`.claude-plugin/plugin.json`, `X.Y.Z`), for linux/amd64 and linux/arm64. There is no floating tag (`latest`) - the server version is
checked against the session-side plugin version, so whoever starts the server picks one version. A version tag that is already published
is never pushed again.

The overlay `compose.image.yaml` is how you pull them. Append that file to the `COMPOSE_FILE` line of the settings file and write two lines,
`FD_IMAGE_REPO` (where the images live) and `FD_IMAGE_TAG` (the version), and all five services start from those images with no build
step. Neither has a default: if one is missing or empty, compose stops while resolving the configuration and names this section (running
containers keep running). Because the overlay removes the build step, every `up -d --build` in this README still works as written - it
builds nothing and pulls only missing images. Without the overlay you get the source build (`flightdeck:local`) as before.

After preparation steps 1-5, run this block in the checkout you fetched to write the settings file (`.off` if you left it switched off).
The version is that checkout's version, and the place is the namespace of the GitHub repository owner the checkout came from - a fork's
checkout gets the fork's images.

```bash
( set -eu
  : '1. The fetched version and the image place. The settings file must have a COMPOSE_FILE line (preparation 4).'
  v=$(sed -n 's/^ *"version": *"\([0-9]*\.[0-9]*\.[0-9]*\)".*/\1/p' .claude-plugin/plugin.json)
  u=$(git remote get-url origin)
  o=$(printf '%s\n' "$u" | sed -E 's#^.*[:/]([^/]+)/[^/]+$#\1#' | tr '[:upper:]' '[:lower:]')
  f=/etc/flightdeck/compose.env
  [ -e "$f" ] || f="$f.off"
  [ -n "$v" ]
  [ -n "$o" ]
  grep -q '^COMPOSE_FILE=' "$f"
  : '2. Append the overlay to the COMPOSE_FILE line (left alone if already there) and write the place and version lines fresh, replacing old ones. Written to a copy, then swapped in.'
  t=$(mktemp "$f.XXXXXX")
  { grep -Ev '^FD_IMAGE_(REPO|TAG)=' "$f" | sed '/^COMPOSE_FILE=/{/compose\.image\.yaml/!s/$/:compose.image.yaml/;}'
    printf 'FD_IMAGE_REPO=ghcr.io/%s\nFD_IMAGE_TAG=%s\n' "$o" "$v"; } > "$t"
  mv "$t" "$f"
  grep -E '^(COMPOSE_FILE|FD_IMAGE_)' "$f"
)
```

If you wrote the switched-off settings file (`.off`), switch it on and start with the start block of "Quick start" step 1. If the server is
already switched on, restart it with `fdc up -d --build`.

- **Upgrading uses the same block.** Run it again in the new version's checkout to change `FD_IMAGE_TAG`, then `fdc up -d --build`. The
  schema upgrade is done by the new image's `migrate`, as with the source build. Upgrade the session-side plugin to the same version.
- **`/fd-update` follows the overlay too.** When the settings file's `COMPOSE_FILE` line has the overlay, that skill carries the newly
  installed plugin version (`version` in that directory's `.claude-plugin/plugin.json`) as `FD_IMAGE_TAG`, pulls that version's images
  before taking the server down (`pull` - if the registry does not have that version yet it stops and leaves the old server running),
  rewrites the settings file's `FD_IMAGE_TAG` line to that version and starts it. It does not change `FD_IMAGE_REPO`. A server without the
  overlay is built from source as before.
- If a freshly published package shows as private, the repository owner switches it to public in the package settings on GitHub (both
  images). A private package cannot be pulled without `docker login ghcr.io`.

## Several repositories

When one product spans several repositories, declare the members in a root `.flightdeck.yaml` and
start once from the root to coordinate them all. See [Several repositories](docs/workspaces.md).

### Subprojects

Split one repository into named path scopes (for example `board` = `web/board`). Definitions live per project in the server
ledger, and every change leaves one revision with who, when, why and what changed.

```bash
fd project sub ls [--history [--limit N]] [--project <project>]   # definitions · revision head · workspace roster (· history)
fd project sub set board web/board --reason "look at the board screen on its own" [--rev N]
fd project sub rm board --reason "merged back" [--rev N]
fd project sub ack --reason "saw the new top-level folder, keep it as is"
fd project sub pin <item> board [--project <project>]   # pin the card to the subproject board
fd project sub pin <item> --auto                        # unpin, read it from its paths
```

- Paths are relative to the repository root. Absolute paths, `..`, globs and backslashes are refused; `a/` and `a//./` read
  as `a`. Case matters. Two names whose scopes overlap (including one containing the other), or a scope that overlaps a member
  repository's place at a workspace root, are refused. A path with leading or trailing spaces, tabs or newlines is refused
  rather than trimmed, and the cleaned form goes through the same checks again (`./C:/src` cleans to a drive form and is
  refused), so sending a stored value back as is always passes.
- With `--rev N` a write is refused when another write came in between (the response carries the current revision and
  definitions). Setting the same scope again still leaves a revision (the reason and base are the record). `ack` changes no
  definition and records "saw the default branch head and top-level names, keep it as is".
- Changes come from a device token with an account (`fd login`) or the screen. Called inside a session, the change is that
  session's (meaning the device attributed it to its own session). If session environment is present but the server cannot
  find that session, nothing is written (not even the queued outbox). If the server cannot be reached before the request
  goes out, it is refused. If the request went out and the response was lost (the connection dropped with no response, or a
  gateway 502 · 503 · 504 whose body is not an fd error), it prints only "result unknown — check with
  `fd project sub ls --history --project <project>`, then retry" (in Korean), without "could not change" - the change may
  already be in (other write commands that need the server take the same branch and say to check with `fd status`). A
  refusal whose status arrived (4xx, or a 503 carrying an fd error body) is a definite refusal even if the body was cut. Sending again with the same idempotency key returns the
  first successful response as it was, and reusing that key for any other write is a 409, whichever came first.
- `--history` lists revisions newest first. `--limit N` sets the number of rows (default and cap 200), and when the response
  reaches a byte cap it stops there and adds "there are older revisions". The top-level names an ack saw are large, so they
  are left out by default (the server does not even read that column) and included only when the API is given `base_top=1`
  (an empty tree is `[]`). If that list is over 1 MiB as JSON the ack is not recorded (409 `subproject_base_too_large`, the
  reason gives the size). Name bytes that are not UTF-8 are stored as U+FFFD.
- The server board's 「갈래」 page (see "Kanban board" above) adds · edits · removes · acks with the same rules (the revision's "where" is
  web, no machine), and reverts one revision to its earlier value. Revert is also an API call (`POST /api/v1/projects/<project>/subprojects`
  with `{"op":"revert","revert":N,"reason":…,"expected_rev":…}`): if the name did not exist before revision N it removes it, otherwise it sets
  that earlier scope - one new revision (op set · rm, the reason prefixed with 「개정 N 되돌리기:」). An unknown revision is 404, an ack
  revision is 409 `subproject_revert_ack` (it did not change a scope). If that earlier scope no longer passes today's scope rules it is 409
  `subproject_revert_unreadable` - set a scope that fits the current rules instead. There is no CLI verb yet.
- The revision history is append-only (triggers block UPDATE, DELETE and TRUNCATE, and the app role has no TRUNCATE). In a
  deployment where the app login owns the tables (roles not split), DDL that disables or drops the triggers cannot be
  blocked - the same limit as the baseline's judgments and events.
- `fd project rm` does not remove a project that has subproject revisions (or whose sessions another project's revisions
  point at).
- The judgment export has no subproject definitions or revisions — restoring from it loses them (`fd export --judgments`
  writes only the judgment closure tables). To keep them too, dump the whole database ("Daily dumps of a Postgres ledger").
- This version guarantees the change shows on the next read (`ls` or GET). There is no live signal to an open board yet.

A card's branch (which subproject it belongs to) is not stored; it is decided from the card's paths when read.

- If every path is inside one subproject's scope, that is the branch. At a workspace root, a member repository's place is
  a branch too (subprojects first, members after). A card with no paths, a path wider than any scope (including the whole
  repository `.`), paths across two or more branches, or a path outside every scope (absolute or with `..`) belongs to the
  project share, shown with the reason and the branches it touched (up to 8, then "and N more").
- `fd show <item>` gets a "branch: …" line in its head, and `fd project sub ls` an "open cards (in progress included)" line
  with each branch's open cards (pinned count) and the project share (both in Korean). A project with no live subproject and no
  workspace member place shows neither line (all its cards are the project share). If show or the board cannot read the definitions or roster, only that axis is left
  out (show says the branch could not be read, with the cause) and the rest is shown as usual.
- `pin` pins a human-chosen subproject to the card - it wins over the path reading. A card in progress can be pinned; a
  closed card refuses a new pin but accepts `--auto` to unpin. A missing name, or one shadowed by the workspace roster, is
  refused. A pin does not change the card's revision number or its human-turn mark. The API takes `expected_pin` (empty
  means "was automatic") and `expected_def_rev` to refuse when another write came in between. `expected_def_rev` is the definitions' revision
  number, and an ack raises it too - after an ack it no longer matches even though the definitions did not change.
- If the pinned name's definition is removed or becomes shadowed, the card is read from its paths and show and ls say the
  pinned subproject is not in the definitions. The `rm` result line gives how many open and closed pins that removal released
  (pins on a name that was live - pins on an already shadowed definition were already read automatically and are not
  counted), or "released pins 0" (in Korean) when there were none. Moving a card to another project unpins it (the move record keeps the previous pin).
- The pin, its record and its idempotency record are one transaction. A retry with the same idempotency key passes the
  current session and roster checks again and then returns the first response as it was (it does not undo a pin changed
  since - the branch in the result line is "the branch at first processing"). Refusals are not stored, so the same key is judged again. Sessions and "result unknown" work as for definition
  writes; the check command for an unknown result is `fd show <item> --project <project>`. An old server that does not know
  this verb (that version answers an unknown path with the dashboard's plain-text 404) gets nothing written (not even the
  queued outbox), and the CLI prints "404 (no code) - the server may be older than this version" with "check the server
  version with fd doctor and, if it is older, upgrade the server with /fd-update" (in Korean).
- Branches take no part in overlap, claim, lane or recommendation judgments. No MCP tool takes a branch argument (the `show`
  branch line only reads it).

When the definitions fall behind the repository's shape (a folder was moved, a new top-level folder appeared), flightdeck
reports it as "stale" (낡음). `ls`, doctor, the board and the banner show the default branch's share: the server compares the tree at the default
branch tip with the definitions, roster and last `ack` baseline read at the same moment. With no definitions it does not
read git at all. No separate warning row or event is written (it is measured on every read).

```
낡음(기본 브랜치 1a2b3c4d5e6f · 개정 7 · 기준 개정 5): 낡음 1건 · 아직 없음 1 · 미확인 1
  ⚠ board 범위 비움. 칠 명령: fd project sub set board web/board --project p --rev 7 --reason 'board 를 web/board 로 옮김' (새 최상위 web 도 함께 풀린다)
  · api, 브랜치 mu-api 에 있음
  ? 새 최상위: 미확인(기준 없음, fd project sub ack). 칠 명령(채워라): fd project sub ack --project p --reason '<사유>'
```

- Marks: `⚠` warning, `·` not yet there, `?` unknown.
  - Scope empty / scope path missing: the scope's paths are (all / some) absent at the tip. If they exist at the HEAD of a
    branch held by a live claim, it is "not yet there" (`· …, 브랜치 B 에 있음`, a short sha for a detached HEAD), not a
    warning. If the claimed branches could not all be read, emptiness is not concluded - it is unknown. A claiming
    session's worktree is read only when its real path is **exactly** an entry of the server repository's worktree list
    (a session opened in a subdirectory, or a worktree gone from the list, is unknown). The board and banner do not use
    HEADs from a worktree-list snapshot older than 5 seconds.
  - Shadowed: a definition whose name equals the project or a member id, or which overlaps a member repository's seat, so
    it is never read as a branch (reported even when the tree cannot be read).
  - New top-level: a top-level name that appeared after the last `ack` and is covered by no scope or member seat. With no
    `ack` ever, this axis is unknown (no baseline). A gitlink (submodule) seat counts as present but is not opened.
- Unknown reasons: no baseline (`no_baseline`) · baseline / health material unreadable from the ledger (`base_unread` ·
  `health_unread`) · no repository path (`no_repo`) · no default branch (`no_ref`) · top-level list truncated / over the
  limit (`top_truncated` · `too_large`) · a top-level name that is not UTF-8 or contains the replacement character (`top_lossy`) · a path that could not be asked
  (`path_refused`) · claimed branches not all read / beyond 16 (`heads_unread` · `heads_capped`) · timeout (`timeout`) ·
  repository not safely readable (`repo_outside` · `lazy_fetch_unguarded`) · other git failures (`git_failed` and so on).
- The command to run carries the target `--project` and the `--rev` at measurement time, so it is refused if another
  write landed in between. Paths are filled in only when a folder move is proven (every path of the scope moved under one
  prefix); otherwise it is a template (`fd project sub set board '<새 경로…>' …`) plus the `rm` alternative. Paths starting
  with `-` (read as a flag even when quoted), control characters, non-UTF-8 names and ambiguous moves (more than one
  destination with the same content - git's pick is just one candidate) also yield a template. Every value a person must
  fill in (paths, reason) is a `<…>` placeholder, so pasting a template unchanged is refused by both the CLI and the
  server (nothing is written). A concrete command's reason fits the server limit (2000 characters): the first few pairs
  and "외 n곳" (n more). Only `ls`
  measures moves - the board JSON and the banner do not start a diff, so theirs are always templates.
- Where it shows: `fd project sub ls` (the block above), the "서브 프로젝트 낡음" line in the server section of `fd doctor`,
  `subproject_health` in the board JSON, and - only when there are warnings - ` · 서브 프로젝트 낡음 N건(fd project sub ls)`
  at the end of the first banner line of a coordinator session (a Claude Code session a person started). It is preceded by the
  coordinator role: ` · 이 세션: 서브 프로젝트 board 조정(보드 알림 받는 곳 등록됨)` (this session: coordinates sub-project board, board
  notification receiver registered) or ` · 이 세션: 프로젝트 조정(보드 알림 받는 곳 건너뜀)` (coordinates the project, receiver skipped).
  The role is which sub-project scope of its repository the folder the session was started in (`CLAUDE_PROJECT_DIR`) lies inside; the
  parenthesis says whether the local receiver file was written so that fd agent on this device can ring the session (registered ·
  skipped · could not register - see "Session doorbell" above). When the start folder could not be measured, or against an old
  server, no role is shown. Which coordinator session a card's notification goes to first (the doorbell ladder: ① the card's own
  sessions ② the card's sub-project ③ the project ④ the workspace root ⑤ the whole project - for each receiving account) is shown by
  the server board: "알림이 갈 칸" in the card detail and the coordinator session lines on the progress page and the kanban branch
  heads (see "Kanban board" above). The per-card `GET /api/v1/inbox?project&item` was retired in 0.104 (410). After `set` ·
  `rm` · `ack` the CLI reads again from the server and prints "남은 낡음(쓰기 개정 N · 지금 개정 M): …" (remaining staleness,
  write revision N · current revision M) - if the two differ, someone else's write came in between. If that read fails, the
  write is still done ("쓰기는 끝났다(개정 N). 남은 낡음은 못 읽었다(…)") and the exit code is 0.
- Not received is not clean: against an old server without this field, `ls` says "낡음: 이 서버는 안 낸다(재지 않았다)" (not
  measured) and doctor says the server does not report it. When the server is unreachable and a cache is shown, the block
  adds "캐시된 응답이라 지금 경고가 아니다" (cached, not a current warning) and the banner gets no tail.
- The end of a `land` turn and of a `finish` reply carries this branch's share (CLI, MCP and `fd lane wait` print the same
  text). While the session worktree's HEAD is not yet an ancestor of the default branch tip, the fork point (merge-base),
  HEAD and tip trees tell what this branch emptied and which top-level names it added:

  ```
  서브 프로젝트 낡음(이 브랜치 몫) 1건:
    ⚠ board 범위 비움. 칠 명령: fd project sub set board web/board --project p --rev 2 --reason 'board 를 web/board 로 옮김' (새 최상위 web 도 함께 풀린다)
  ```

  - Only the first 3 come with commands; the rest are counted as "외 n건(이 브랜치 몫이라 fd project sub ls 에는 없다)"
    (n more - `ls` shows only the default branch's share). An `ack` for a top-level name this branch added only takes
    effect after landing ("프로젝트 몫이면 랜딩 뒤: …").
  - `land` starts one rename diff, only when a scope was emptied, to fill in the command. `finish` starts no new diff, so
    its command is a template.
  - After landing, `land` says nothing and `finish` prints one line only when the default branch's share has warnings:
    "서브 프로젝트 낡음 N건(기본 브랜치, 이 브랜치 탓인지는 안 쟀다): fd project sub ls" (N stale on the default branch, not
    checked whether this branch caused them).
  - If the ancestry check fails (no such ref, no common ancestor) it is not folded into "not landed yet" - it is unknown.
    The session worktree is looked up in the server repository's worktree list (not found means HEAD unknown).
  - The tail is measured only **after** the turn or the finish has committed, within what is left of the reply deadline
    (3 seconds from when the request came in). Past it the tail reads "서브 프로젝트 낡음(이 브랜치 몫): 미확인(시간 초과)"
    (unknown, timed out) and the turn or finish still succeeds. The `finish` tail is part of the first reply, so resending
    with the same idempotency key returns that tail as is instead of measuring again. With no definitions there is no
    tail, and an old server has none either (it is never shown as "0").
- Time limits are 2 seconds for the board and the banner, 5 seconds for `ls` and doctor. Past them only that axis is
  unknown (timeout); everything else is shown as usual.
- Limits:
  - The HEAD of a claimed branch is read by finding the session's worktree in the server repository's worktree list.
    Worktrees on other machines are not found and become unknown (the server repository's HEAD is not used instead).
  - The `ack` baseline keeps names only. If a name that was a gitlink at baseline time becomes a directory of the same name
    (or the reverse), it is not reported as a new top-level name.
  - If part of the ledger material cannot be read, only the stages from there on are unknown (if only the baseline is
    unreadable, scope and shadowing are still reported).

## When the server is down

`SessionStart` injects a banner, so no agent acts as if coordination exists when it does not:

```
⚠ 조정 서버 미도달(http://localhost:7420, 마지막 접속 14:02 · 37분 전).
  되는 것: 코드 작성·커밋·조사 전부. 이미 선점한 항목의 작업.
  안 되는 것: 새 항목 선점 · 다른 세션의 현재 상태.
```

("Coordination server unreachable. Still works: writing code, committing, research, work on items you
already claimed. Does not: claiming new items, other sessions' current state.")

Reads return the last snapshot marked as stale; judgments and notes queue up and replay on reconnect.
Claims, counters and the landing lane are refused — allowing them offline would make exclusion a lie.

## Troubleshooting

Run `fd doctor` first. It names each platform axis and the server state one by one.

| Symptom | Where to look |
|---|---|
| The board is empty | If nobody holds an item, that is normal. Otherwise start with `FD_URL` in `fd doctor` |
| Hooks do nothing | Run `bin/fd` directly — without Go you get a notice |
| Tools do not show up | Is `type` in `.mcp.json` set to `stdio`? |
| `브랜치 ?(못 읽음)` ("branch ? (unreadable)") on the board | The repositories are not mounted into the server container (`FD_REPOS`) |
| No card for a codex session | Hooks are not approved yet — open the `codex` TUI once |
| 403 `transport_refused` from a private-network plaintext server | What it accepts in "Self-hosting without a certificate", and "transport refusals" in `fd doctor` |
| `자격증명 전송 거절` ("credential transport refused") or no plaintext consent | Run `fd login http://…` for that address again in a terminal (step 4 of "Self-hosting without a certificate") |

## Design principles

1. **No write API for anything derivable.** Enforced by absence, not by validation.
2. **No feature that adds concepts a session must memorize.** Add tools and the tail of the
   discipline — handoffs, followups — is the first thing to drop.
3. **REST is the consistency path; MCP is a thin shell over it.** Both call the same functions.

And there is **no liveness boolean.** flightdeck never answers "is that session alive?" with yes or no;
it shows the age of each signal instead, because that judgment was wrong twice in measurement. The
reasons, and the list of what was deliberately not built, are in [Concepts](docs/concepts.md) and the
design of record, [DESIGN.md](DESIGN.md) (Korean).

## In production

In the August 2026 ledger, **24 sessions on one machine signalled within the same 10-minute window**,
and 22 of them were touching the same two repositories. In the first ten days, 601 overlap
prescriptions went out and sessions queued for landing 157 times across the two repositories.

## Development

The repository root is the plugin root. The server, CLI, MCP server and hooks all come from one Go
module in `server/`.

```bash
cd server
gofmt -l .                                            # must print nothing
go vet ./... && GOOS=linux go vet ./... && GOOS=windows go vet ./...
# tests: start the PG test container, pass it as FD_TEST_PG, take it down afterwards (takes a few minutes)
(p=fdtest-$(basename "$(dirname "$PWD")"); trap 'docker compose -f ../compose.test.yaml -p "$p" down' EXIT; trap 'exit 143' HUP INT TERM; docker compose -f ../compose.test.yaml -p "$p" up -d --wait && FD_TEST_PG="postgres://postgres@$(docker compose -f ../compose.test.yaml -p "$p" port pg-test 5432)/postgres?sslmode=disable" go test ./...)
```

The tests run on Postgres. The test-only container is `compose.test.yaml` (Docker required), and the tests
take its address from `FD_TEST_PG`. Without `FD_TEST_PG` the tests **fail** rather than skip. The one line
above starts, runs and takes down, and it takes the container down even when a test fails or the shell is cut off.

A push that changes code bumps `version` in `.claude-plugin/plugin.json` too — otherwise
`/plugin update` never fetches the new code. Layout and the reasons behind each gate are in
[Development](docs/development.md).

## Origin

flightdeck grew inside the plugin collection [kweiza-cc-plugins](https://github.com/Kweiza/kweiza-cc-plugins)
as `plugins/flightdeck`, and was split out here on 2026-09-24 at 0.38.3. Earlier history, and the commit
shas that the docs and code comments cite, live in that repository.

## License

MIT — see [LICENSE](LICENSE).

The Wanted Sans font bundled with the server board is under the SIL Open Font License 1.1 — see
[OFL.txt](server/internal/web/assets/board/font/OFL.txt).
