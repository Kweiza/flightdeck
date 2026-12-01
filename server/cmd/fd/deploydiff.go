package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// runDeployDiff 는 `fd deploy-diff` 다. 표준 입력으로 JSON 둘을 차례로 받는다: 도는 컨테이너의 `docker inspect` 배열, 그리고 다음
// 기동이 쓸 렌더(`docker compose config --format json`). 갱신 사슬(fd-update 스킬)이 옛 서버를 내리기 **전에** 부른다 - 다르면
// 1 로 끝나 사슬이 내리지 않는다.
//
// ★ 렌더는 실제 up 과 **같은 입력**(같은 판 자리 · 선택 파일 · 토큰 · 인증 단계 · UID/GID · 저장소 마운트)으로 뜬 것이어야 한다 -
// 그 입력을 고르는 것은 사슬이고, 이 명령은 둘을 구조로 맞대기만 한다. 문자열 두 개(FD_DB · 볼륨 이름)를 찾던 맞대기는 게시
// 주소 · 원장 기록 자리(/ledger) · 시크릿 파일이 바뀐 렌더를 같다고 냈다.
// ★ 맞대는 것은 늘 도는 서비스 셋(deployServices)의 게시 포트(주소 포함) · 마운트(원본 · 대상) · 원장 환경 키(deployLedgerEnv)다.
// one-shot(migrate · db-roles)은 맞대지 않는다 - 매 up 에 다시 만들어진다.
// ★ 출력은 다른 칸의 **이름**(서비스 · 칸 · 대상 경로 · 키 이름)뿐이다. 값(원본 경로 · 게시 주소 · 환경 값)은 싣지 않는다 - 입력의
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
	diffs := deployDiff(running, next)
	if len(diffs) == 0 {
		fmt.Fprintln(out, "deploy-diff: 같다 - 다음 기동의 게시 포트 · 마운트 · 원장 환경이 도는 컨테이너와 같다")
		return 0
	}
	fmt.Fprintln(out, "deploy-diff: 다음 기동이 도는 컨테이너와 다르다(칸 이름만 낸다 - 값은 docker inspect 와 같은 입력의 compose config 로 본다):")
	for _, d := range diffs {
		fmt.Fprintln(out, "  "+d)
	}
	return 1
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

// deployShape 는 서비스 하나의 맞댈 모양이다: 게시 포트 집합, 마운트(대상 → 원본), 원장 환경(키 → 값, 없으면 키가 없다).
type deployShape struct {
	ports  map[string]bool
	mounts map[string]string
	env    map[string]string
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
	keys := deployLedgerEnv[c.Config.Labels["com.docker.compose.service"]]
	for _, kv := range c.Config.Env {
		k, v, _ := strings.Cut(kv, "=")
		if slices.Contains(keys, k) {
			s.env[k] = v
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
