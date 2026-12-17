package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/runview"
	"github.com/kweiza/flightdeck/internal/store"
)

// 작업자 run 표시 훅(`fd hook worker-run`)이다 - 조정 대화가 띄운 작업자의 시작 · 끝을 서버의 표시 원장에 보고한다.
//
// ★ 업무 훅(worker-card · worker-close)과 **다른 프로세스**다. hooks.json 이 같은 하네스 사건(PreToolUse Agent · SubagentStop)에 이 명령을
// async 로 따로 달고, 하네스는 같은 stdin 을 명령마다 따로 준다. 그래서:
//   - 업무 훅의 페이로드 해석 · 출력 · 반환은 main 그대로다. 이 훅의 해석 실패 · 지연 · 패닉 · 망 실패는 업무 훅에 닿지 않는다.
//   - 이 훅은 출력이 없고(async 라 하네스가 읽지도 않는다) 업무 꼬리표 · 닫기를 하지 않는다.
//   - 페이로드는 칸마다 따로 해석한다(runField) - 한 칸의 꼴이 틀려도 다른 칸은 읽는다.
//   - 파일은 표시 폴더(runDisplayDirName) 하나에만 쓰고 그 안만 청소한다. 업무 표식(fd-worker-once) · 띄우기 기록(fd-worker-cards) · 복구
//     묶음(fd-worker-close.rejected)은 읽지도 쓰지도 않는다. 작업자 meta.json 은 하네스 파일이라 읽기만 한다.
//   - 보내기는 업무 아웃박스 · 캐시를 쓰지 않는다. 서버의 표시 경로(/api/v1/runs/*)는 업무 한도 · 인증 풀과 따로다(api 의 display.go).
//   - **표시를 배선했다고 이미 안 서버에만 보낸다**(runServerKnown): 옛 서버는 없는 경로에 404 를 내기 전에 업무 한도 · 인증을 태우므로
//     모르는 서버에 보내면 표시 보고가 업무 몫을 먹는다. 아는 길은 다른 훅이 /healthz 로 이미 적어 두는 능력 표지 캐시(caps.json 의
//     worker_runs)뿐이다 - 이 훅은 확인용 요청을 새로 보내지 않는다. 모르면 스풀에 남기고(보관 상한 안) 다음 훅이 다시 잰다.
//   - 보고는 지은 때의 목적지 · 자격(토큰 지문)과 기기 id 에 묶는다(runBinding) - 다시 로그인 · 다른 서버로 바뀐 뒤의 옛 보고는 지금
//     토큰으로 보내지 않고 버린다(남의 계정 · 기기로 적히지 않게).

// runDisplayDirName 은 표시 폴더 이름이다(workerHooksDir 아래 - 업무 폴더들과 형제, 겹치지 않는다).
const runDisplayDirName = "fd-run-display"

// 표시 스풀의 상한이다.
const (
	runSpoolKeep     = 3 * 24 * time.Hour // 이보다 오래된 보고는 안 보내고 지운다
	runSpoolMax      = 256                // 남길 보고 수 - 넘으면 오래된 것부터 지운다
	runSendMax       = 32                 // 한 번에 보낼 보고 수
	runSendBudget    = 5 * time.Second    // 한 번의 보내기 전체 기한
	runSendLockStale = time.Minute        // 이보다 오래된 보내기 잠금은 죽은 프로세스의 것으로 보고 지운다
)

// runBinding 은 보고를 묶는 주체 좌표다: Endpoint 는 목적지와 토큰의 지문(endpointPrint - 토큰 원값은 안 남는다), Device 는 그 토큰과 함께
// 받은 기기 id(fd login, 공용 토큰이면 빈 글)다. 계정 · 기기는 서버가 토큰으로 정하므로 토큰 지문이 같아야 같은 주체다 - 다시 로그인하면
// 새 토큰이라 옛 보고는 버린다(표시라 잃어도 된다).
type runBinding struct {
	Endpoint string `json:"endpoint"`
	Device   string `json:"device,omitempty"`
}

// runBindingOf 는 이 실행이 실제로 보낼 주소 · 토큰 · 기기 id 의 묶음이다.
func (a *App) runBindingOf() runBinding {
	return runBinding{Endpoint: endpointPrint(Endpoint{URL: a.cli.URL, Token: a.cli.Token}), Device: strings.TrimSpace(a.cli.Endpoint.DeviceID)}
}

// runSpoolEntry 는 스풀 파일 하나다. 묶음(runBinding)이 지금 실행과 다르면 보내지 않고 지운다.
type runSpoolEntry struct {
	runBinding
	Path string          `json:"path"`
	Body json.RawMessage `json:"body"`
}

// runField 는 페이로드의 칸 하나를 글로 읽는다. 없거나 글이 아니면 빈 글이다(다른 칸에 번지지 않는다).
func runField(m map[string]json.RawMessage, key string) string {
	var s string
	if err := json.Unmarshal(m[key], &s); err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

// runFields 는 JSON 객체 하나의 칸들이다. 객체가 아니면 nil 이다.
func runFields(raw []byte) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

// RunDisplayReport 는 훅 페이로드에서 지을 표시 보고다(경로와 본문). 보고할 것이 없으면 path 가 빈 글이다. 프로젝트는 cwd 로 찾는다
// (project 함수 - 저장소 밖이면 빈 글). 순수에 가깝다 - 읽는 것은 페이로드와 작업자 meta.json(끝)뿐이다.
func RunDisplayReport(raw []byte, project func(cwd string) string) (path string, body any) {
	m := runFields(raw)
	if m == nil {
		return "", nil
	}
	switch runField(m, "hook_event_name") {
	case "PreToolUse":
		// 작업자가 띄운 작업자는 업무 훅도 꼬리표를 안 단다 - 표시도 안 센다
		if runField(m, "agent_id") != "" {
			return "", nil
		}
		in := runFields(m["tool_input"])
		if workerSkipTypes[runField(in, "subagent_type")] {
			return "", nil
		}
		var items []string
		for _, id := range WorkerCardIDs(runField(in, "prompt")) {
			if id != "none" && !slices.Contains(items, id) {
				items = append(items, id)
			}
		}
		if len(items) > store.RunCardMax {
			items = items[:store.RunCardMax]
		}
		start := runview.StartInput{ToolUse: runField(m, "tool_use_id"), CC: runField(m, "session_id"), Items: items}
		if len(items) == 0 || start.ToolUse == "" || start.CC == "" {
			return "", nil
		}
		if start.Project = project(runField(m, "cwd")); start.Project == "" {
			return "", nil
		}
		if runview.CheckStart(start) != "" {
			return "", nil
		}
		return api.RunsStartPath, start
	case "SubagentStop":
		meta, err := workerLaunchOf(runField(m, "agent_transcript_path"))
		if err != nil || meta.ParentAgentID != "" {
			return "", nil
		}
		end := runview.EndInput{ToolUse: strings.TrimSpace(meta.ToolUseID), AgentID: runField(m, "agent_id")}
		if !store.RunIDValid(end.AgentID) {
			end.AgentID = ""
		}
		if runview.CheckEnd(end) != "" {
			return "", nil
		}
		return api.RunsEndPath, end
	}
	return "", nil
}

// hookWorkerRun 은 `fd hook worker-run` 이다: 보고를 표시 스풀에 적고 스풀을 보낸다. 출력이 없고 실패는 로그 한 줄이다.
func (a *App) hookWorkerRun(ctx context.Context, raw []byte) {
	dir := a.runDisplayDir()
	if dir == "" || a.cli == nil || strings.TrimSpace(a.cli.URL) == "" || strings.TrimSpace(a.cli.Token) == "" {
		return // 자리 · 서버 · 자격증명이 없으면 보고할 길이 없다(표시라 조용히 끝낸다)
	}
	path, body := RunDisplayReport(raw, func(cwd string) string {
		root := flightdeckRoot(cwd)
		if root == "" {
			return ""
		}
		a.bindProject(resolveProject(a.env, root))
		return a.TargetProject("")
	})
	if path != "" {
		if err := runSpoolPut(dir, a.runBindingOf(), path, body, time.Now()); err != nil {
			a.log.Warn("작업자 run 표시 보고를 못 적었다(업무와 무관)", "error", err.Error())
		}
	}
	ctx, cancel := context.WithTimeout(ctx, runSendBudget)
	defer cancel()
	a.runSpoolSend(ctx, dir)
}

// runDisplayDir 은 표시 폴더다(없으면 만든다). 설정 폴더가 없거나 못 만들면 빈 글이다.
func (a *App) runDisplayDir() string {
	base := workerHooksDir(a.env)
	if base == "" {
		return ""
	}
	dir := filepath.Join(base, runDisplayDirName)
	if err := os.MkdirAll(filepath.Join(dir, "spool"), 0o700); err != nil {
		return ""
	}
	return dir
}

// runSpoolPut 은 보고 하나를 스풀 파일로 적는다(임시 파일 → 이름 바꾸기 - 반쯤 쓰인 파일을 보내지 않는다). 이름이 시각 순이라 보내기가
// 오래된 것부터 고른다.
func runSpoolPut(dir string, bind runBinding, path string, body any, now time.Time) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	rec, err := json.Marshal(runSpoolEntry{runBinding: bind, Path: path, Body: b})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(rec)
	name := fmt.Sprintf("%020d-%s.json", now.UnixNano(), hex.EncodeToString(sum[:6]))
	tmp := filepath.Join(dir, "spool", "."+name+".tmp")
	if err := os.WriteFile(tmp, rec, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "spool", name))
}

// runSpoolNames 는 스풀의 보고 파일 이름이다(오래된 것부터). 임시 파일(.tmp)은 빼되, runSpoolKeep 을 넘은 임시 파일은 지운다.
func runSpoolNames(spool string, now time.Time) []string {
	ents, err := os.ReadDir(spool)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") {
			if info, ierr := e.Info(); ierr == nil && now.Sub(info.ModTime()) > runSpoolKeep {
				_ = os.Remove(filepath.Join(spool, n))
			}
			continue
		}
		if strings.HasSuffix(n, ".json") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// runSpoolAge 는 스풀 파일 이름의 시각에서 잰 나이다. 이름이 꼴 밖이면 아주 오래된 것으로 본다(지운다).
func runSpoolAge(name string, now time.Time) time.Duration {
	head, _, _ := strings.Cut(name, "-")
	ns, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		return runSpoolKeep + time.Hour
	}
	return now.Sub(time.Unix(0, ns))
}

// runServerKnown 은 지금 서버가 표시 경로를 배선했다고 이미 아는가다: 다른 훅이 /healthz 로 적어 둔 능력 표지 캐시(caps.json - 수명
// capsTTL)에 worker_runs 가 섰다. 캐시가 없거나 낡았거나 서버 이름이 없으면 모른다 - 모르면 안 보낸다(파일 머리의 ★).
func (a *App) runServerKnown(now time.Time) bool {
	server := a.cli.Endpoint.Server
	if JudgeServerName(server) != nil {
		return false
	}
	root, err := turnRoot(agentRoot(a.env, homeDir(a.env)), server)
	if err != nil {
		return false
	}
	defer root.close()
	caps, ok := readCaps(root, now)
	return ok && caps.WorkerRuns
}

// runSpoolSend 는 스풀을 보낸다. 보내기 잠금(O_EXCL)을 못 잡으면 다른 훅이 보내는 중이니 그냥 끝낸다. 서버가 표시를 배선했다고 모르면
// (runServerKnown) 낡은 보고만 치우고 아무것도 안 보낸다. 2xx · 영구 거절(4xx, 429 · 408 제외)은 지우고, 망 실패 · 5xx · 429 · 408 은
// 남긴 채 멈춘다(서버가 아픈데 계속 두드리지 않는다).
func (a *App) runSpoolSend(ctx context.Context, dir string) {
	lock := filepath.Join(dir, "send.lock")
	if info, err := os.Stat(lock); err == nil && time.Since(info.ModTime()) > runSendLockStale {
		_ = os.Remove(lock)
	}
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	f.Close()
	defer os.Remove(lock)

	spool := filepath.Join(dir, "spool")
	now := time.Now()
	names := runSpoolNames(spool, now)
	if over := len(names) - runSpoolMax; over > 0 {
		for _, n := range names[:over] {
			_ = os.Remove(filepath.Join(spool, n))
		}
		names = names[over:]
	}
	known, bind := a.runServerKnown(now), a.runBindingOf()
	sent := 0
	for _, n := range names {
		if sent >= runSendMax || ctx.Err() != nil {
			return
		}
		p := filepath.Join(spool, n)
		if runSpoolAge(n, now) > runSpoolKeep {
			_ = os.Remove(p)
			continue
		}
		var e runSpoolEntry
		b, rerr := os.ReadFile(p)
		if rerr != nil || json.Unmarshal(b, &e) != nil || e.runBinding != bind {
			_ = os.Remove(p) // 못 읽음 · 다른 서버 · 다른 자격 · 다른 기기의 보고는 버린다(표시 - 모르는 경로 · 꼴 밖 본문은 runSendOne 이 버린다)
			continue
		}
		if !known {
			continue // 표시를 배선했다고 모르는 서버 - 남겨 두고 다음 훅이 다시 잰다(보관 상한이 치운다)
		}
		sent++
		keep, err := a.runSendOne(ctx, e)
		if keep {
			if err != nil {
				a.log.Debug("작업자 run 표시 보고를 못 보냈다 - 다음 훅이 다시 보낸다", "error", err.Error())
			}
			return
		}
		_ = os.Remove(p)
	}
}

// runSendOne 은 보고 하나를 보낸다. keep 은 다시 보낼 것인가다(망 실패 · 서버 일시 거절).
func (a *App) runSendOne(ctx context.Context, e runSpoolEntry) (keep bool, err error) {
	// 본문은 정해진 꼴로 다시 읽어 그 형으로 보낸다 - 스풀 파일의 날 바이트를 그대로 싣지 않는다(꼴 밖이면 버린다)
	var resp *http.Response
	switch e.Path {
	case api.RunsStartPath:
		var v runview.StartInput
		if json.Unmarshal(e.Body, &v) != nil || runview.CheckStart(v) != "" {
			return false, nil
		}
		resp, err = a.cli.open(ctx, http.MethodPost, e.Path, v, "", nil)
	case api.RunsEndPath:
		var v runview.EndInput
		if json.Unmarshal(e.Body, &v) != nil || runview.CheckEnd(v) != "" {
			return false, nil
		}
		resp, err = a.cli.open(ctx, http.MethodPost, e.Path, v, "", nil)
	default:
		return false, nil
	}
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode/100 == 2:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500:
		return true, errors.New("서버 일시 거절 " + strconv.Itoa(resp.StatusCode))
	}
	return false, nil // 영구 거절(옛 서버의 404 · 꼴 400 · 기기 아님 403) - 버린다
}
