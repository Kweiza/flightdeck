---
name: fd-setup
description: Set up this machine. Measure the state, decide server vs client, then install and start only what is missing. "셋업" · "설치" · "처음 켰다" · "서버가 안 뜬다" · use on a machine where the plugin was just switched on.
---

# Setup

`fd setup` makes the call. This skill only **asks · gets approval · runs · confirms**.

## 1. Measure first

```
fd setup
```

It gives the role (server/client) · the address and **where it came from** · reachability ·
what is missing · what to do. Do not invent — what is not printed here, this tool does not know.

## 2. If it is already done, ask and stop

`할 일 없음` ("nothing to do") means setup is in place. **Ask only whether to change the configuration;
otherwise do nothing.** Overwriting a working config is this skill's most common accident.

## 3. Otherwise, ask for the role

- **Server** — this machine runs the coordination server. Other sessions attach here.
- **Client** — attach to a server already running. **Ask for the address too** (`https://<host>:7420`).

If `fd setup` printed `Windows 는 지원하지 않는다` (Windows is unsupported), **stop there.**
Point to WSL and nothing more; never talk as if setup succeeded — neither hooks nor MCP come up.

## 4. Show the commands, get approval, then run

Put the plan's commands **on screen verbatim**, get approval, then run them. Say so for anything marked `[관리자 권한]` (admin
rights): the user must know what goes onto their own machine, and why. **Never run what is marked `[직접]` (by hand)**: the
person types it in their own terminal (a password or a browser approval is involved). When they say it is done, run `fd setup`
again. Do not invent commands the plan does not have; not knowing the distro is no reason to take shots at package managers.

An `인증` (auth) line of `거절` (rejected) or `확인 못 함` (unconfirmed) is not ready, whatever else says.
`■ 계정 단계로 옮길 때` (when moving to the accounts stage) is advice, not a to-do: relay it and run none of it until
the person asks. The order is the README's "Moving to the accounts stage". `■ 보드 알림 초인종(fd agent)` (the board
notification doorbell) is apart from the verdict: show its `$ fd agent install` and its why (a user service on this machine; with
`fd observe --on` it also observes - README), run it only after approval, and relay its last line (`AGENT_READY …` or `AGENT_INSTALL_FAILED: …`) as is.

## 5. Save and confirm

```
fd setup --url <url> [--token-file <token file> | --token -]   # never a token value on argv: ps and shell history keep it
fd doctor
```

An accounts-stage server takes `fd login <url>` (`[직접]`) instead; `--token*` refuses a device token.
After saving, you must relay **"Claude Code 를 다시 시작해야 훅·MCP 가 이 값을 본다"** (restart Claude Code so
hooks and MCP see this value). MCP reads the environment once at startup; without it: "set up, yet broken".

## 6. If this repo is a root that holds other repos

Only when the user says so — **never scan** (sub-directories that look like repos include worktrees and other people's
clones). Ask which repos it manages, write the block into the root's `.flightdeck.yaml`, and relay the three silent failures:

```yaml
workspace:
  members:
    - project: search-api          # omit and the last path segment becomes the id
      path: platform-search-api
```

1. **Commit it.** The server reads the committed file, not the working tree.
2. Block style only — flow (`{members: […]}`), tabs, absolute paths and paths outside the root are
   **refused with a reason**, never folded to zero members.
3. `fd status` must now print `워크스페이스 루트 · 멤버 N건`; if not, the session response says why
   (file missing · block missing · parse failure) — read it out. In a container the member paths must
   sit inside the mounted tree (`FD_REPOS`) or that member's branch stays `?(못 읽음)`.

## What it does not do

Installing without approval · commands not in the plan · running a `[직접]` command for the person ·
pretending success on Windows · writing config files directly (`fd setup` owns the format) · starting
another server when one is already running · **discovering workspace members by scanning** (they are declared).
