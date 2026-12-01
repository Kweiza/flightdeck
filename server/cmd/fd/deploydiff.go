package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
)

// runDeployDiff 는 `fd deploy-diff` 다. 표준 입력으로 JSON 둘을 차례로 받는다: 도는 컨테이너의 `docker inspect` 배열, 그리고 다음
// 기동이 쓸 렌더(`docker compose config --format json`). 갱신 사슬(fd-update 스킬)이 옛 서버를 내리기 **전에** 부른다 - 다르면
// 1 로 끝나 사슬이 내리지 않는다.
//
// ★ 렌더는 실제 up 과 **같은 입력**(같은 판 자리 · 선택 파일 · 토큰 · 인증 단계 · UID/GID · 저장소 마운트)으로 뜬 것이어야 한다 -
// 그 입력을 고르는 것은 사슬이고, 이 명령은 둘을 구조로 맞대기만 한다. 문자열 두 개(FD_DB · 볼륨 이름)를 찾던 맞대기는 게시
// 주소 · 원장 기록 자리(/ledger) · 시크릿 파일이 바뀐 렌더를 같다고 냈다.
// ★ 맞대는 것은 늘 도는 서비스 셋(deployServices)의 게시 포트(주소 포함) · 마운트(원본 · 대상) · 원장 환경 키(deployLedgerEnv)와,
// 서버의 기동 명령 --db(FD_DB 보다 먼저인 원장 - FD_DB 만 보면 명령으로 바꾼 원장을 같다고 낸다)다.
// one-shot(migrate · db-roles)은 맞대지 않는다 - 매 up 에 다시 만들어진다.
// ★ 구조가 같아도 새 서버가 기동 판정에서 서면 내린 뒤에 선다 - 렌더의 flightdeck 환경 · 기동 명령으로 서버와 같은 판정을 돌린다
// (deployStartGate). 거절이면 1 이다.
// ★ 사슬은 이 명령을 새 판의 **flightdeck 서비스 일회 컨테이너**(`compose run --no-deps flightdeck deploy-diff`)로 올리기와 같은
// 입력(UID/GID · 토큰 · 선택 파일)에서 부른다 - 새 서버와 같은 마운트 · 사용자로 돌아야 인증서 파일 읽기(auth.ServerTLSConfig)와
// 원장 관문(ledgerGate 의 /data 원장 자리)이 서버가 볼 것을 본다.
// ★ 출력은 다른 칸의 **이름**(서비스 · 칸 · 대상 경로 · 키 이름)과 기동 판정의 거절 코드뿐이다. 값(원본 경로 · 게시 주소 · 환경 값)은 싣지 않는다 - 입력의
// inspect 에는 서버 토큰(FD_TOKEN)도 들어 있다. 입력을 읽지 못하면 2 로 끝나고 무엇을 못 읽었는지만 낸다.
func runDeployDiff(args []string, stdin io.Reader, out io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(out, "deploy-diff: 인자를 받지 않는다 - 표준 입력으로 docker inspect 배열과 compose config JSON 을 차례로 준다")
		return 2
	}
	dec := json.NewDecoder(stdin)
	var running []inspectedContainer
	if err := dec.Decode(&running); err != nil {
		fmt.Fprintln(out, "deploy-diff: 첫 입력(도는 컨테이너의 docker inspect 배열)을 읽지 못했다")
		return 2
	}
	var next renderedDeploy
	if err := dec.Decode(&next); err != nil {
		fmt.Fprintln(out, "deploy-diff: 둘째 입력(다음 기동의 compose config JSON)을 읽지 못했다")
		return 2
	}
	diffs, refusals := deployDiff(running, next), deployStartGate(running, next)
	if len(diffs) == 0 && len(refusals) == 0 {
		fmt.Fprintln(out, "deploy-diff: 같다 - 다음 기동의 게시 포트 · 마운트 · 원장 환경이 도는 컨테이너와 같고, 새 서버의 기동 판정(인증 · 전송 · 토큰 · 듣는 주소 · 원장 인증 단계)을 지난다")
		return 0
	}
	if len(diffs) > 0 {
		fmt.Fprintln(out, "deploy-diff: 다음 기동이 도는 컨테이너와 다르다(칸 이름만 낸다 - 값은 docker inspect 와 같은 입력의 compose config 로 본다):")
		for _, d := range diffs {
			fmt.Fprintln(out, "  "+d)
		}
	}
	if len(refusals) > 0 {
		fmt.Fprintln(out, "deploy-diff: 다음 기동의 서버가 기동 판정에서 선다 - 내리면 새 서버가 뜨지 않는다(거절 코드 · 칸 이름만 낸다):")
		for _, r := range refusals {
			fmt.Fprintln(out, "  "+r)
		}
	}
	return 1
}

// deployStartGate 는 다음 기동의 flightdeck 서비스가 기동 판정에서 서는가다 - 렌더의 환경 · 기동 명령으로 서버와 **같은 함수**
// (parseServeFlags · judgeServeStart)를 돌리고, 원장의 인증 단계 표지 판정(auth.JudgeLedgerMode)을 도는 서버의 FD_AUTH 와 맞댄다.
// 비면 선다는 근거가 없다. 줄은 거절 코드와 칸 이름뿐이다(값 · 처방 글은 싣지 않는다 - startRefusal 의 ★).
//
// ★ 원장 표지는 도는 서버의 명시한 FD_AUTH 다. 그 서버는 기동 때 명시한 단계를 원장에 적었거나(noteLedgerMode), 명시하지 않았으면
// accounts 표지가 없는 원장이라 떴다(gateLedgerMode) - 어느 쪽이든 표지는 그 값으로 읽힌다.
// ★ 인증서 파일(FD_TLS=files 의 FD_TLS_CERT · FD_TLS_KEY)은 서버와 같은 함수(auth.ServerTLSConfig)로 실제로 읽어 짝을 잰다 - 이름만
// 잘못 적은 키 파일은 judgeServeStart 를 지나고 기동에서야 선다. 이 명령이 새 서버와 같은 마운트 · UID/GID 로 돌 때(위 ★)만 그 읽기가
// 서버의 읽기다. 거절 줄은 코드와 칸 이름뿐이다(오류 글에는 파일 경로가 든다).
// ★ 기동 명령: compose 렌더의 command 가 없으면(null) 이미지의 CMD(serve)지만, `command: []` 는 이미지 기본값이 아니라 **빈 명령**이다
// (fd 가 인자 없이 2 로 끝난다) - 거절이다. entrypoint 도 같다(빈 목록도 덮어쓰기다). 명령의 --db 는 FD_DB 보다 먼저라 원장 관문은
// 서버처럼 그 값(resolveDBPath)으로 돈다.
func deployStartGate(running []inspectedContainer, next renderedDeploy) []string {
	r, ok := next.Services["flightdeck"]
	if !ok {
		return nil // deployDiff 가 「렌더에 없다」로 이미 선다
	}
	env := renderedEnv(r.Environment)
	opts, ok := renderedServe(r.Entrypoint, r.Command, env)
	if !ok {
		return []string{"flightdeck: 기동 판정 거절(command) - 칸 entrypoint · command(fd serve 와 그 플래그가 아니다)"}
	}
	ac, _, err := judgeServeStart(env, opts.addr)
	if ref := (*startRefusal)(nil); errors.As(err, &ref) {
		return []string{"flightdeck: 기동 판정 거절(" + ref.Code + ") - 칸 " + strings.Join(ref.Fields, " · ")}
	} else if err != nil {
		return []string{"flightdeck: 기동 판정 거절(unknown)"}
	}
	if _, err := auth.ServerTLSConfig(ac.TLS); err != nil {
		return []string{"flightdeck: 기동 판정 거절(tls-files) - 칸 FD_TLS_CERT · FD_TLS_KEY"}
	}
	if err := ledgerGate(env, resolveDBPath(env, opts.db), strings.TrimSpace(opts.db) != "", 0); err != nil {
		return []string{"flightdeck: 기동 판정 거절(ledger) - 칸 FD_DB · command --db"}
	}
	recorded := ""
	for _, c := range running {
		if c.Config.Labels["com.docker.compose.service"] != "flightdeck" {
			continue
		}
		for _, kv := range c.Config.Env {
			if k, v, _ := strings.Cut(kv, "="); k == "FD_AUTH" {
				recorded = v
			}
		}
	}
	if v := auth.JudgeLedgerMode(ac.Mode, ac.ModeExplicit, recorded); v.Refuse {
		return []string{"flightdeck: 기동 판정 거절(ledger-mode) - 칸 FD_AUTH"}
	}
	return nil
}

// renderedEnv 는 렌더의 environment 를 env 조회로 읽는다(값 없는 키는 없는 것이다).
func renderedEnv(m map[string]*string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		if !ok || v == nil {
			return "", false
		}
		return *v, true
	}
}

// renderedServe 는 entrypoint · command 가 이미지의 진입점(fd)으로 `fd serve` 를 띄우는지와 그 플래그다. nil 은 덮어쓰지 않은
// 것(이미지 값)이고, 빈 목록은 덮어쓴 것이다 - command 의 빈 목록은 serve 가 아니다.
func renderedServe(entrypoint, command []string, env func(string) (string, bool)) (serveOptions, bool) {
	args := command
	if args == nil {
		args = []string{"serve"} // 이미지의 CMD
	}
	if entrypoint != nil || len(args) == 0 || args[0] != "serve" {
		return serveOptions{}, false
	}
	opts, err := parseServeFlags(args[1:], env, io.Discard)
	return opts, err == nil
}

// deployServices 는 맞대는 서비스다 - 늘 도는 셋.
var deployServices = []string{"db", "db-backup", "flightdeck"}

// deployLedgerEnv 는 서비스마다 맞대는 원장 환경 키다: 어느 원장(DB · 계정 · 비밀번호 파일)과 원장 기록 자리를 고르는 키.
// 이미지가 심는 키(PATH · PG_VERSION …)는 렌더에 없어 맞대지 않는다.
var deployLedgerEnv = map[string][]string{
	"db":         {"POSTGRES_DB"},
	"db-backup":  {"FD_DB_BACKUP_DIR", "PGDATABASE", "PGHOST", "PGPASSFILE", "PGPORT", "PGUSER"},
	"flightdeck": {"FD_DB", "FD_LEDGER", "PGPASSFILE"},
}

type inspectedContainer struct {
	Config struct {
		Env    []string          `json:"Env"`
		Cmd    []string          `json:"Cmd"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		PortBindings map[string][]struct {
			HostIP   string `json:"HostIp"`
			HostPort string `json:"HostPort"`
		} `json:"PortBindings"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`
}

type renderedDeploy struct {
	Services map[string]struct {
		Entrypoint  []string           `json:"entrypoint"`
		Command     []string           `json:"command"`
		Environment map[string]*string `json:"environment"`
		Ports       []struct {
			HostIP    string          `json:"host_ip"`
			Target    json.RawMessage `json:"target"`
			Published string          `json:"published"`
			Protocol  string          `json:"protocol"`
		} `json:"ports"`
		Volumes []struct {
			Type   string `json:"type"`
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"volumes"`
		Secrets []struct {
			Source string `json:"source"`
			Target string `json:"target"`
		} `json:"secrets"`
	} `json:"services"`
	Volumes map[string]struct {
		Name string `json:"name"`
	} `json:"volumes"`
	Secrets map[string]struct {
		File string `json:"file"`
	} `json:"secrets"`
}

// deployShape 는 서비스 하나의 맞댈 모양이다: 게시 포트 집합, 마운트(대상 → 원본), 원장 환경(키 → 값, 없으면 키가 없다), 그리고
// 서버(flightdeck)면 기동 명령의 --db(FD_DB 보다 먼저인 원장, 없으면 빈 값).
type deployShape struct {
	ports  map[string]bool
	mounts map[string]string
	env    map[string]string
	db     string
}

// anonVolume 은 이미지의 VOLUME 이 만든 이름 없는 볼륨이다(64자 16진). 렌더에는 없다 - 맞대지 않는다.
var anonVolume = regexp.MustCompile(`^[0-9a-f]{64}$`)

func runningShape(c inspectedContainer) deployShape {
	s := deployShape{ports: map[string]bool{}, mounts: map[string]string{}, env: map[string]string{}}
	for port, binds := range c.HostConfig.PortBindings {
		for _, b := range binds {
			s.ports[b.HostIP+"|"+b.HostPort+"|"+port] = true
		}
	}
	for _, m := range c.Mounts {
		switch {
		case m.Type == "volume" && anonVolume.MatchString(m.Name):
		case m.Type == "volume":
			s.mounts[m.Destination] = "volume:" + m.Name
		default:
			s.mounts[m.Destination] = m.Type + ":" + m.Source
		}
	}
	svc := c.Config.Labels["com.docker.compose.service"]
	keys := deployLedgerEnv[svc]
	all := map[string]*string{}
	for _, kv := range c.Config.Env {
		k, v, _ := strings.Cut(kv, "=")
		all[k] = &v
		if slices.Contains(keys, k) {
			s.env[k] = v
		}
	}
	// 도는 컨테이너의 Cmd 는 이미지 진입점(fd) 뒤의 인자다.
	if svc == "flightdeck" && len(c.Config.Cmd) > 0 && c.Config.Cmd[0] == "serve" {
		if opts, err := parseServeFlags(c.Config.Cmd[1:], renderedEnv(all), io.Discard); err == nil {
			s.db = opts.db
		}
	}
	return s
}

func renderedShape(d renderedDeploy, svc string) deployShape {
	r := d.Services[svc]
	s := deployShape{ports: map[string]bool{}, mounts: map[string]string{}, env: map[string]string{}}
	for _, p := range r.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		s.ports[p.HostIP+"|"+p.Published+"|"+strings.Trim(string(p.Target), `"`)+"/"+proto] = true
	}
	for _, v := range r.Volumes {
		switch {
		case v.Type == "volume" && v.Source == "":
		case v.Type == "volume":
			name := v.Source
			if top, ok := d.Volumes[v.Source]; ok && top.Name != "" {
				name = top.Name
			}
			s.mounts[v.Target] = "volume:" + name
		default:
			s.mounts[v.Target] = v.Type + ":" + v.Source
		}
	}
	// compose(스웜 밖)는 파일 시크릿을 /run/secrets/<대상> 에 bind 로 붙인다 - 도는 컨테이너의 inspect 에는 bind 마운트로 보인다.
	for _, sec := range r.Secrets {
		target := sec.Target
		if target == "" {
			target = sec.Source
		}
		if !strings.HasPrefix(target, "/") {
			target = "/run/secrets/" + target
		}
		s.mounts[target] = "bind:" + d.Secrets[sec.Source].File
	}
	for _, k := range deployLedgerEnv[svc] {
		if v, ok := r.Environment[k]; ok && v != nil {
			s.env[k] = *v
		}
	}
	if svc == "flightdeck" {
		if opts, ok := renderedServe(r.Entrypoint, r.Command, renderedEnv(r.Environment)); ok {
			s.db = opts.db
		}
	}
	return s
}

// deployDiff 는 다른 칸의 이름이다(차례가 정해진 목록). 비면 같다.
func deployDiff(running []inspectedContainer, next renderedDeploy) []string {
	got := map[string][]inspectedContainer{}
	for _, c := range running {
		svc := c.Config.Labels["com.docker.compose.service"]
		got[svc] = append(got[svc], c)
	}
	var diffs []string
	for _, svc := range deployServices {
		_, rendered := next.Services[svc]
		switch {
		case len(got[svc]) == 0:
			diffs = append(diffs, svc+": 도는 컨테이너가 없다")
			continue
		case len(got[svc]) > 1:
			diffs = append(diffs, svc+": 도는 컨테이너가 둘 이상이다")
			continue
		case !rendered:
			diffs = append(diffs, svc+": 다음 기동의 렌더에 없다")
			continue
		}
		was, will := runningShape(got[svc][0]), renderedShape(next, svc)
		if !maps.Equal(was.ports, will.ports) {
			diffs = append(diffs, svc+": 게시 포트")
		}
		for _, target := range unionKeys(was.mounts, will.mounts) {
			if was.mounts[target] != will.mounts[target] {
				diffs = append(diffs, svc+": 마운트 "+target)
			}
		}
		for _, k := range unionKeys(was.env, will.env) {
			a, inA := was.env[k]
			b, inB := will.env[k]
			if a != b || inA != inB {
				diffs = append(diffs, svc+": 환경 "+k)
			}
		}
		if was.db != will.db {
			diffs = append(diffs, svc+": 기동 명령 --db")
		}
	}
	return diffs
}

func unionKeys(a, b map[string]string) []string {
	seen := map[string]bool{}
	for k := range a {
		seen[k] = true
	}
	for k := range b {
		seen[k] = true
	}
	out := slices.Collect(maps.Keys(seen))
	sort.Strings(out)
	return out
}
