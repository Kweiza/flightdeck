package main

// 배포 정의(compose.yaml · compose.postgres.yaml · server/Dockerfile · deploy/db-roles.sh)의 시험.
//
// ★ compose 는 **글자가 아니라 렌더한 설정**으로 잰다(`docker compose config --format json`). 덮개 파일은 서비스를 합치므로
//   (depends_on 은 맵째 합쳐지고, command 는 갈아 끼워지고, volumes 는 대상 경로로 합쳐진다) 파일 하나의 글자로는 실제로
//   도는 모양이 안 보인다. 이 저장소가 이미 한 번 밟은 자리다 - 글자만 보던 시험이 한 번도 안 돈 command 를 못박고 있었다
//   (TestComposeCommandsDoNotRepeatTheEntrypoint 머리말). docker CLI(compose 플러그인)가 없으면 **실패**한다 - 건너뛰면 아무것도
//   안 잰 채 초록이다. 렌더는 도커 데몬에 붙지 않는다.

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

type composeModel struct {
	Services map[string]composeSvc `json:"services"`
	Volumes  map[string]struct {
		Name     string `json:"name"`
		External bool   `json:"external"`
	} `json:"volumes"`
	Networks map[string]struct {
		Name     string `json:"name"`
		External bool   `json:"external"`
	} `json:"networks"`
	Secrets map[string]struct {
		File string `json:"file"`
	} `json:"secrets"`
}

type composeSvc struct {
	Image string `json:"image"`
	Build *struct {
		Context    string `json:"context"`
		Dockerfile string `json:"dockerfile"`
	} `json:"build"`
	ContainerName string             `json:"container_name"`
	Command       []string           `json:"command"`
	Entrypoint    []string           `json:"entrypoint"`
	Restart       string             `json:"restart"`
	User          string             `json:"user"`
	Profiles      []string           `json:"profiles"`
	Environment   map[string]*string `json:"environment"`
	DependsOn     map[string]struct {
		Condition string `json:"condition"`
		Restart   bool   `json:"restart"`
	} `json:"depends_on"`
	Volumes []struct {
		Type     string `json:"type"`
		Source   string `json:"source"`
		Target   string `json:"target"`
		ReadOnly bool   `json:"read_only"`
		Bind     struct {
			CreateHostPath *bool `json:"create_host_path"`
		} `json:"bind"`
	} `json:"volumes"`
	Secrets []struct {
		Source string `json:"source"`
		Target string `json:"target"`
	} `json:"secrets"`
	Ports       []json.RawMessage `json:"ports"`
	Healthcheck struct {
		Test []string `json:"test"`
	} `json:"healthcheck"`
}

func (s composeSvc) env(k string) (string, bool) {
	v, ok := s.Environment[k]
	if !ok || v == nil {
		return "", false
	}
	return *v, true
}

// mount 는 컨테이너 쪽 경로 target 에 붙은 것의 원천이다(없으면 ok=false).
func (s composeSvc) mount(target string) (source string, readOnly, ok bool) {
	for _, v := range s.Volumes {
		if v.Target == target {
			return v.Source, v.ReadOnly, true
		}
	}
	return "", false, false
}

func (s composeSvc) secretNames() []string {
	var out []string
	for _, x := range s.Secrets {
		out = append(out, x.Source)
	}
	sort.Strings(out)
	return out
}

func (m composeModel) serviceNames() []string {
	var out []string
	for n := range m.Services {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// deployHome 은 렌더에 주는 가짜 홈이다. `~` 와 ${HOME} 기본값이 이 자리로 펼쳐져, 시험이 이 머신의 홈을 안 본다.
const deployHome = "/home/fdtest"

// renderCompose 는 저장소 루트의 compose 파일들을 env 만 준 채 렌더한다. 이 머신의 FD_* · COMPOSE_* · PG* 환경과 루트의
// .env 는 읽지 않는다(빈 --env-file 을 준다) - 개발자의 설정이 시험의 답을 바꾸면 안 된다.
func renderCompose(t *testing.T, env map[string]string, extraArgs []string, files ...string) (composeModel, string, error) {
	t.Helper()
	raw, stderr, err := renderComposeJSON(t, env, extraArgs, files...)
	if err != nil {
		return composeModel{}, stderr, err
	}
	var m composeModel
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("compose config 의 JSON 을 못 읽었다: %v\n%s", err, raw)
	}
	return m, stderr, nil
}

// renderComposeJSON 은 renderCompose 의 렌더 그대로(compose config JSON)다. files 는 저장소 루트 기준이고, 절대 경로면 그 파일이다 -
// 프로젝트 디렉토리는 어느 쪽이든 저장소 루트다(옛 판의 파일을 지금 자리에서 렌더하는 시험).
func renderComposeJSON(t *testing.T, env map[string]string, extraArgs []string, files ...string) ([]byte, string, error) {
	t.Helper()
	root := pluginRoot(t)
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker CLI 가 없다 - 배포 정의의 시험은 compose 가 렌더한 설정으로 잰다(건너뛰지 않는다): %v", err)
	}
	empty := filepath.Join(t.TempDir(), "empty.env")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"compose", "--env-file", empty, "--project-directory", root, "-p", "fdtest-deploy"}
	for _, f := range files {
		if !filepath.IsAbs(f) {
			f = filepath.Join(root, f)
		}
		args = append(args, "-f", f)
	}
	args = append(args, extraArgs...)
	args = append(args, "config", "--format", "json")
	cmd := exec.Command("docker", args...)
	var keep []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "FD_") || strings.HasPrefix(k, "COMPOSE_") || strings.HasPrefix(k, "PG") || k == "HOME" {
			continue
		}
		keep = append(keep, kv)
	}
	// docker CLI 는 compose 플러그인을 설정 자리($HOME/.docker)에서 찾는다 - 홈을 바꾸기 전에 그 자리를 고정한다.
	if os.Getenv("DOCKER_CONFIG") == "" {
		if h, err := os.UserHomeDir(); err == nil {
			keep = append(keep, "DOCKER_CONFIG="+filepath.Join(h, ".docker"))
		}
	}
	keep = append(keep, "HOME="+deployHome)
	for k, v := range env {
		keep = append(keep, k+"="+v)
	}
	cmd.Env = keep
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, errb.String(), err
	}
	return out.Bytes(), errb.String(), nil
}

func mustRender(t *testing.T, env map[string]string, extraArgs []string, files ...string) composeModel {
	t.Helper()
	m, stderr, err := renderCompose(t, env, extraArgs, files...)
	if err != nil {
		t.Fatalf("compose config(%v) 가 실패했다: %v\n%s", files, err, stderr)
	}
	return m
}

// pgLayerEnv 는 Postgres 겹을 렌더할 때 운영자가 주는 값이다(시크릿 두 자리와 덤프 자리는 필수).
func pgLayerEnv() map[string]string {
	return map[string]string{
		"FD_PG_SERVER_PGPASS_HOST": "/etc/fdtest/server.pgpass",
		"FD_PG_BACKUP_PGPASS_HOST": "/etc/fdtest/backup.pgpass",
		"FD_BACKUP_HOST":           "/srv/fdtest/backups",
		"FD_DUMP_TIMEOUT":          "45m",
		"FD_UID":                   "1234",
		"FD_GID":                   "5678",
	}
}

func renderPG(t *testing.T) composeModel {
	t.Helper()
	return mustRender(t, pgLayerEnv(), nil, "compose.yaml", "compose.postgres.yaml")
}

// TestComposeBaseIsTheOldPostgresLayer 는 원장 배치가 compose.yaml 하나에 있는지 잰다: 그 파일 하나의 렌더가 빈 덮개
// (compose.postgres.yaml)를 얹은 렌더와 같고(옛 선택 파일의 COMPOSE_FILE 줄이 같은 배치를 고른다), 준비(pgpass 두 자리 · 덤프 자리) 없는
// `up` 은 설정 해석 단계에서 README 「Postgres 로 띄우기」를 대며 선다 - compose 는 설정이 안 서면 컨테이너를 하나도 안 바꾼다.
//
// ★ 렌더가 무엇을 묶는지(서비스 · 원장 URL · 마운트 · 시크릿)는 TestComposePostgresLayerWiring 이 잰다 - 두 조합이 같은 마운트를 함께
// 잃어도 여기는 같다고 낸다. 옛 판의 compose.yaml + 덮개와 같은지는 TestComposeRenderMatchesTheFrozenOldLayers 가 얼린 렌더로 잰다.
func TestComposeBaseIsTheOldPostgresLayer(t *testing.T) {
	env := pgLayerEnv()
	env["FD_PG_DATABASE"] = "other"
	env["FD_PG_SERVER_USER"] = "someone"
	base := mustRender(t, env, nil, "compose.yaml")
	if over := mustRender(t, env, nil, "compose.yaml", "compose.postgres.yaml"); !reflect.DeepEqual(base, over) {
		t.Fatalf("빈 덮개를 얹은 렌더가 compose.yaml 하나의 렌더와 다르다 - 옛 선택 파일이 다른 배치를 고른다:\n%+v\n%+v", base, over)
	}
	if got := base.serviceNames(); !slices.Equal(got, []string{"db", "db-backup", "db-roles", "flightdeck", "migrate"}) {
		t.Fatalf("compose.yaml 의 서비스가 %v 다", got)
	}
	_, stderr, err := renderCompose(t, nil, nil, "compose.yaml")
	if err == nil || !strings.Contains(stderr, "README 「Postgres 로 띄우기」") {
		t.Fatalf("준비 없는 compose.yaml 이 설정 해석에서 안 섰다(%v):\n%s", err, stderr)
	}
}

// sqliteLastCommit 은 태그 sqlite-last 의 커밋(0.64.1)이다 - 원장 배치가 아직 base(compose.yaml) + 덮개(compose.postgres.yaml)
// 둘이던 마지막 판이다.
const sqliteLastCommit = "777d366c2536867f6daa00f6675164613375fed6"

// oldLayersGolden 은 그 판의 compose.yaml + compose.postgres.yaml 을 pgLayerEnv · 같은 프로젝트 이름 · 같은 디렉토리로 렌더한
// compose config JSON 을 얼린 것이다(저장소 루트는 @ROOT@ 로 바꿔 둔다). FDT_FREEZE_OLD_LAYERS=1 이면 그 커밋의 두 파일을
// `git show` 로 꺼내 다시 얼린다 - 그 커밋이 있는 체크아웃에서만 된다.
const oldLayersGolden = "testdata/compose-sqlite-last-postgres.json"

// TestComposeRenderMatchesTheFrozenOldLayers 는 지금 compose.yaml 하나의 렌더가 옛 판의 base + 덮개 렌더와 칸 하나까지 같은지다. 갱신
// 사슬은 옛 판(덮개를 고르는 선택 파일)으로 도는 서버를 새 판 compose.yaml 로 다시 띄운다 - 두 렌더가 다르면 같은 선택 파일 · 입력이
// 다른 배치를 띄운다. 지금 판의 두 조합끼리 맞대는 TestComposeBaseIsTheOldPostgresLayer 는 이것을 못 본다(둘 다 새 파일이다).
//
// ★ 다르면 다른 칸의 JSON 자리를 낸다. 의도한 배치 변경이면 이 고정본이 아니라 갱신 사슬 · README 의 갱신 절을 먼저 본다 - 옛 판에서
// 오는 사용자의 배치가 바뀐다는 뜻이다. compose CLI 가 렌더의 꼴을 바꿨으면(칸이 새로 붙는 등) FDT_FREEZE_OLD_LAYERS=1 로 다시 얼린다.
func TestComposeRenderMatchesTheFrozenOldLayers(t *testing.T) {
	root := pluginRoot(t)
	normalize := func(raw []byte) []byte {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("compose config 의 JSON 을 못 읽었다: %v", err)
		}
		v = replaceStrings(v, root, "@ROOT@")
		out, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return append(out, '\n')
	}
	golden := filepath.Join(root, "server", "cmd", "fd", oldLayersGolden)
	if os.Getenv("FDT_FREEZE_OLD_LAYERS") == "1" {
		dir := t.TempDir()
		var files []string
		for _, f := range []string{"compose.yaml", "compose.postgres.yaml"} {
			body, err := exec.Command("git", "-C", root, "show", sqliteLastCommit+":"+f).Output()
			if err != nil {
				t.Fatalf("옛 판의 %s 를 꺼내지 못했다: %v", f, err)
			}
			files = append(files, filepath.Join(dir, f))
			if err := os.WriteFile(files[len(files)-1], body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		raw, stderr, err := renderComposeJSON(t, pgLayerEnv(), nil, files...)
		if err != nil {
			t.Fatalf("옛 판의 base + 덮개 렌더가 실패했다: %v\n%s", err, stderr)
		}
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, normalize(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("옛 판 렌더의 고정본이 없다(FDT_FREEZE_OLD_LAYERS=1 로 얼린다): %v", err)
	}
	raw, stderr, err := renderComposeJSON(t, pgLayerEnv(), nil, "compose.yaml")
	if err != nil {
		t.Fatalf("compose.yaml 렌더가 실패했다: %v\n%s", err, stderr)
	}
	if got := normalize(dropAttachCopySinceOldLayers(t, dropNetworkChangedSinceOldLayers(t, dropEnvAddedSinceOldLayers(t, raw), want))); !bytes.Equal(got, want) {
		var a, b any
		_ = json.Unmarshal(want, &a)
		_ = json.Unmarshal(got, &b)
		t.Fatalf("compose.yaml 하나의 렌더가 옛 판(%s)의 base + 덮개 렌더와 다르다 - 다른 자리: %v", oldLayersGolden, jsonDiffPaths("", a, b))
	}
}

// envAddedSinceOldLayers 는 옛 판 뒤에 서버(flightdeck) 환경에 새로 붙은 칸이다. 옛 판에서 오는 선택 파일에는 그 줄이 없으니 빈 값으로
// 렌더돼야 하고, 서버는 빈 값을 없는 칸과 같게 읽는다(envOr) - 그러면 옛 판과 같은 배치다. 빈 값이 아니면(기본값이 붙으면) 옛 판에서
// 오는 사용자의 동작이 바뀌므로 맞대기 전에 선다.
var envAddedSinceOldLayers = []string{"FD_ALLOWED_HOSTS", "FD_ATTACH_QUOTA", "FD_ATTACH_IMAGE_MAX", "FD_ATTACH_VIDEO_MAX", "FD_ATTACH_FILE_MAX",
	"FD_OBS_SHADOW", "FD_OBS_SHADOW_EVERY", "FD_AUTO_REGISTER", "FD_GIT_READER"}

// envSetSinceOldLayers 는 옛 판 뒤에 서버 환경에 값과 함께 붙은 칸과 그 값이다. 옛 판에 없던 기능을 켜는 칸만 둔다 - 옛 동작을 바꾸지
// 않는다: FD_ATTACH_DIR 은 첨부 자리(이미 묶인 /data 아래 새 디렉토리)이고, 옛 판에는 첨부 표면이 없었다. 값이 다르면 선다.
var envSetSinceOldLayers = map[string]string{"FD_ATTACH_DIR": "/data/attachments"}

// dropEnvAddedSinceOldLayers 는 렌더 JSON 에서 envAddedSinceOldLayers 의 칸을 뺀다 - 칸마다 빈 값으로 렌더됐는지 먼저 잰다.
func dropEnvAddedSinceOldLayers(t *testing.T, raw []byte) []byte {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("compose config 의 JSON 을 못 읽었다: %v", err)
	}
	svcs, _ := v["services"].(map[string]any)
	fd, _ := svcs["flightdeck"].(map[string]any)
	env, ok := fd["environment"].(map[string]any)
	if !ok {
		t.Fatalf("렌더에 flightdeck 서비스의 environment 가 없다")
	}
	for _, k := range envAddedSinceOldLayers {
		if got, ok := env[k]; !ok || got != "" {
			t.Fatalf("옛 판 뒤에 붙은 칸 %s 가 빈 값으로 렌더되지 않았다(%v, 있음 %v) - 옛 판에서 오는 선택 파일의 배치가 바뀐다", k, got, ok)
		}
		delete(env, k)
	}
	for k, want := range envSetSinceOldLayers {
		if got, ok := env[k]; !ok || got != want {
			t.Fatalf("옛 판 뒤에 붙은 칸 %s 가 %q 로 렌더되지 않았다(%v, 있음 %v)", k, want, got, ok)
		}
		delete(env, k)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// dropNetworkChangedSinceOldLayers 는 옛 판 뒤에 바뀐 망 칸(최상위 networks.default)을 옛 판 렌더(want)의 것으로 되돌린다 - 먼저 그
// 칸이 의도한 모양(배포 이름의 고정 이름 `flightdeck-net`, external, 그 밖의 칸은 비었거나 없음)인지 잰다. 옛 판은 compose 프로젝트의 기본 망
// (`<프로젝트>_default`)이라 판 디렉토리마다 새 망 · 새 게이트웨이였고, FD_TLS=proxy 의 신뢰 주소(게이트웨이)가 갱신마다 어긋났다
// (compose.yaml 의 networks ★). 옛 판에서 오는 사용자는 그 망을 한 번 만든다(fd-update 3 · README 「Postgres 로 띄우기」 준비 1) - 그
// 밖의 배치는 옛 판과 같아야 한다. 서비스마다의 망 칸(networks.default: null)은 옛 판과 같다(되돌리지 않는다).
// dropAttachCopySinceOldLayers 는 옛 판 뒤에 db-backup 에 붙은 첨부 사본 칸(FD_DB_BACKUP_ATTACH_SRC · 서버와 같은 원천 ~/.flightdeck 의
// 읽기 전용 /data)을 뺀다 - 의도한 모양인지 먼저 잰다. 옛 판에는 첨부 표면이 없었고 사본은 그 자리가 있을 때만 돈다(옛 동작을 바꾸지
// 않는다).
func dropAttachCopySinceOldLayers(t *testing.T, raw []byte) []byte {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("compose config 의 JSON 을 못 읽었다: %v", err)
	}
	svcs, _ := v["services"].(map[string]any)
	bak, _ := svcs["db-backup"].(map[string]any)
	env, _ := bak["environment"].(map[string]any)
	if got := env["FD_DB_BACKUP_ATTACH_SRC"]; got != "/data/attachments" {
		t.Fatalf("옛 판 뒤에 붙은 db-backup 의 FD_DB_BACKUP_ATTACH_SRC 가 %v 다 - /data/attachments 여야 한다", got)
	}
	delete(env, "FD_DB_BACKUP_ATTACH_SRC")
	vols, _ := bak["volumes"].([]any)
	kept, dropped := vols[:0:0], 0
	for _, x := range vols {
		m, _ := x.(map[string]any)
		if m["target"] == "/data" {
			if m["read_only"] != true {
				t.Fatalf("db-backup 의 /data 가 읽기 전용이 아니다: %v", m)
			}
			dropped++
			continue
		}
		kept = append(kept, x)
	}
	if dropped != 1 {
		t.Fatalf("db-backup 의 /data 마운트가 %d개다 - 하나여야 한다", dropped)
	}
	bak["volumes"] = kept
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func dropNetworkChangedSinceOldLayers(t *testing.T, raw, want []byte) []byte {
	t.Helper()
	var v, old map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("compose config 의 JSON 을 못 읽었다: %v", err)
	}
	if err := json.Unmarshal(want, &old); err != nil {
		t.Fatalf("옛 판 렌더의 고정본을 못 읽었다: %v", err)
	}
	nets, _ := v["networks"].(map[string]any)
	def, _ := nets["default"].(map[string]any)
	if len(nets) != 1 || def["name"] != "flightdeck-net" || def["external"] != true {
		t.Fatalf("옛 판 뒤에 바뀐 망 칸이 의도한 모양(이름 flightdeck-net · external)이 아니다: %v", nets)
	}
	// 그 밖의 칸은 compose 판마다 내기도 빼기도 한다(external 망의 빈 ipam 따위) - 비었거나 없으면 된다. 값이 있으면 의도 밖의 망 설정이다.
	for k, x := range def {
		if k == "name" || k == "external" {
			continue
		}
		if !emptyJSON(x) {
			t.Fatalf("옛 판 뒤에 바뀐 망 칸 %s 에 값(%v)이 있다 - 이름 · external 밖의 망 설정은 의도하지 않았다", k, x)
		}
	}
	v["networks"] = old["networks"]
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// emptyJSON 은 JSON 값이 비었는가다(null · false · 빈 글 · 빈 객체 · 빈 배열).
func emptyJSON(x any) bool {
	switch v := x.(type) {
	case nil:
		return true
	case bool:
		return !v
	case string:
		return v == ""
	case map[string]any:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return false
}

// replaceStrings 는 JSON 값 v 의 모든 문자열(키 포함)에서 from 을 to 로 바꾼다.
func replaceStrings(v any, from, to string) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, from, to)
	case []any:
		for i := range x {
			x[i] = replaceStrings(x[i], from, to)
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[strings.ReplaceAll(k, from, to)] = replaceStrings(e, from, to)
		}
		return out
	}
	return v
}

// jsonDiffPaths 는 두 JSON 값이 다른 자리(경로)다.
func jsonDiffPaths(at string, a, b any) []string {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		keys := map[string]bool{}
		for k := range am {
			keys[k] = true
		}
		for k := range bm {
			keys[k] = true
		}
		var out []string
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			out = append(out, jsonDiffPaths(at+"."+k, am[k], bm[k])...)
		}
		return out
	}
	if reflect.DeepEqual(a, b) {
		return nil
	}
	return []string{at}
}

// TestComposePostgresLayerWiring 은 compose.postgres.yaml 을 얹은 렌더가 배포의 약속대로 묶였는지 잰다.
//
// 재는 것: 서비스 다섯과 순서(db → migrate → db-roles → 서버 · 매일 덤프), 원장 URL, 누가 무엇을 붙이나(소켓 볼륨은 관리
// 컨테이너만, 덤프 자리는 migrate 와 db-backup 만, 시크릿은 쓰는 쪽만), 매일 덤프가 migrate 를 다시 만들 때 멈추는 것(restart),
// 접속 규칙 파일, 비밀번호가 환경 변수 · URL 에 없는 것.
func TestComposePostgresLayerWiring(t *testing.T) {
	m := renderPG(t)
	if got := m.serviceNames(); !slices.Equal(got, []string{"db", "db-backup", "db-roles", "flightdeck", "migrate"}) {
		t.Fatalf("Postgres 겹의 서비스가 %v 다", got)
	}
	db, mig, roles, srv, bak := m.Services["db"], m.Services["migrate"], m.Services["db-roles"], m.Services["flightdeck"], m.Services["db-backup"]

	// 원장 DB. 이름(컨테이너 · 두 볼륨)은 TestComposePostgresNamesFollowOneInstance 가 잰다.
	// 접속 규칙: 볼륨 안 pg_hba.conf 가 아니라 이미지에 구운 파일 하나를 기동마다 읽는다(실제 거절은 TestPGHBARejectsSuperuserOverTCP).
	if !slices.Equal(db.Command, []string{"postgres", "-c", "hba_file=" + pgHBATarget}) {
		t.Errorf("db 의 command 가 %q 다 - hba_file 로 deploy/pg_hba.conf 만 읽어야 이미 있는 볼륨도 초사용자의 TCP 를 거절한다", db.Command)
	}
	wantBaked(t, "db", db, pgHBATarget, "pg_hba.conf")
	if hc := db.Healthcheck.Test; !slices.Contains(hc, "pg_isready") || hc[slices.Index(hc, "-U")+1] == "postgres" {
		t.Errorf("db 의 healthcheck 가 %q 다 - 초사용자로 재면 접속 규칙이 10초마다 거절 줄을 로그에 남긴다", hc)
	}
	if len(db.Ports) != 0 {
		t.Errorf("db 가 포트를 낸다(%s) - compose 망 밖에 원장을 열지 않는다", db.Ports)
	}
	if src, _, ok := db.mount("/var/lib/postgresql/data"); !ok || src != "pgdata" {
		t.Errorf("db 의 데이터 자리가 %q 다 - pgdata 볼륨이어야 한다", src)
	}
	if v, _ := db.env("POSTGRES_PASSWORD_FILE"); v != "/proc/sys/kernel/random/uuid" {
		t.Errorf("db 의 POSTGRES_PASSWORD_FILE 이 %q 다 - 초사용자는 아무도 모르는 난수여야 한다(네트워크로 못 붙는다)", v)
	}
	if v, _ := db.env("POSTGRES_DB"); v != "flightdeck" {
		t.Errorf("db 의 POSTGRES_DB 가 %q 다", v)
	}

	// 관리 컨테이너(migrate): 초사용자 · 소켓 · 덤프 자리.
	if !slices.Equal(mig.Command, []string{"migrate"}) {
		t.Errorf("Postgres 겹 migrate 의 command 가 %q 다 - `--db /data/fd.db` 가 남으면 SQLite 파일을 올린다", mig.Command)
	}
	if d := mig.DependsOn["db"]; d.Condition != "service_healthy" {
		t.Errorf("migrate 가 db 를 %q 로 기다린다 - service_healthy 여야 한다", d.Condition)
	}
	if v, _ := mig.env("FD_DB"); v != "postgres://postgres@/flightdeck?host=/var/run/postgresql" {
		t.Errorf("migrate 의 FD_DB 가 %q 다 - 초사용자로 소켓에 붙어야 한다(빈 DB 의 준비는 초사용자만 한다)", v)
	}
	if v, _ := mig.env("FD_BACKUP_DIR"); v != "/backups" {
		t.Errorf("migrate 의 FD_BACKUP_DIR 이 %q 다", v)
	}
	for k, want := range map[string]string{"PGHOST": "/var/run/postgresql", "PGPORT": "5432", "PGUSER": "postgres", "PGDATABASE": "flightdeck"} {
		if v, _ := mig.env(k); v != want {
			t.Errorf("migrate 의 %s 가 %q 다 - %q 여야 한다(psql · pg_restore · 되돌리기 스크립트가 읽는다)", k, v, want)
		}
	}
	migBackups, _, ok := mig.mount("/backups")
	if !ok || migBackups != pgLayerEnv()["FD_BACKUP_HOST"] {
		t.Errorf("migrate 의 /backups 가 %q 다 - FD_BACKUP_HOST 여야 한다", migBackups)
	}

	// 접속 계정 one-shot.
	if d := roles.DependsOn["migrate"]; d.Condition != "service_completed_successfully" {
		t.Errorf("db-roles 가 migrate 를 %q 로 기다린다 - 묶음 역할 fd_app 은 migrate 의 준비가 만든다", d.Condition)
	}
	if !slices.Equal(roles.Entrypoint, []string{"sh", "/usr/local/bin/fd-db-roles"}) || roles.Restart != "no" {
		t.Errorf("db-roles 의 entrypoint · restart 가 %q · %q 다", roles.Entrypoint, roles.Restart)
	}
	wantBaked(t, "db-roles", roles, "/usr/local/bin/fd-db-roles", "db-roles.sh")
	if got := roles.secretNames(); !slices.Equal(got, []string{"fd_pg_backup_pgpass", "fd_pg_server_pgpass"}) {
		t.Errorf("db-roles 의 시크릿이 %v 다 - 두 계정의 pgpass 둘이어야 한다", got)
	}
	for k, want := range map[string]string{
		"FD_PG_SERVER_USER": "fd_server", "FD_PG_BACKUP_USER": "fd_backup", "PGHOST": "/var/run/postgresql", "PGUSER": "postgres",
		"FD_PG_SERVER_PGPASS": "/run/secrets/fd_pg_server_pgpass", "FD_PG_BACKUP_PGPASS": "/run/secrets/fd_pg_backup_pgpass",
	} {
		if v, _ := roles.env(k); v != want {
			t.Errorf("db-roles 의 %s 가 %q 다 - %q 여야 한다", k, v, want)
		}
	}

	// 서버: 앱 계정 · TCP · 시크릿 하나.
	for dep, cond := range map[string]string{"db": "service_healthy", "db-roles": "service_completed_successfully", "migrate": "service_completed_successfully"} {
		if d := srv.DependsOn[dep]; d.Condition != cond {
			t.Errorf("서버가 %s 를 %q 로 기다린다 - %q 여야 한다", dep, d.Condition, cond)
		}
	}
	dsn, _ := srv.env("FD_DB")
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "postgres" || u.Host != "db:5432" || u.Path != "/flightdeck" || u.User.Username() != "fd_server" {
		t.Errorf("서버의 FD_DB 가 %q 다 - postgres://fd_server@db:5432/flightdeck 여야 한다", dsn)
	} else if _, has := u.User.Password(); has || u.RawQuery != "" {
		t.Errorf("서버의 FD_DB(%q)에 비밀번호나 질의가 있다 - 비밀번호는 pgpass 파일로만 넘긴다(docker inspect 에 보인다)", dsn)
	}
	if v, _ := srv.env("PGPASSFILE"); v != "/run/secrets/fd_pg_server_pgpass" {
		t.Errorf("서버의 PGPASSFILE 이 %q 다", v)
	}
	if got := srv.secretNames(); !slices.Equal(got, []string{"fd_pg_server_pgpass"}) {
		t.Errorf("서버의 시크릿이 %v 다 - 서버 계정의 pgpass 하나여야 한다(덤프 계정의 것을 서버가 읽으면 안 된다)", got)
	}

	// 매일 덤프.
	if d := bak.DependsOn["migrate"]; d.Condition != "service_completed_successfully" || !d.Restart {
		t.Errorf("db-backup 의 migrate 의존이 %+v 다 - 성공을 기다리고(restart: true) migrate 를 다시 만들 때 먼저 멈춰야 판올림의 DDL 이 덤프의 잠금에 안 걸린다", d)
	}
	if d := bak.DependsOn["db-roles"]; d.Condition != "service_completed_successfully" {
		t.Errorf("db-backup 이 db-roles 를 %q 로 기다린다 - 덤프 계정은 db-roles 가 만든다", d.Condition)
	}
	if len(bak.Profiles) != 0 {
		t.Errorf("db-backup 이 profile %v 뒤에 있다 - Postgres 겹을 얹으면 늘 떠야 한다", bak.Profiles)
	}
	for k, want := range map[string]string{
		"PGHOST": "db", "PGPORT": "5432", "PGDATABASE": "flightdeck", "PGUSER": "fd_backup",
		"PGPASSFILE": "/run/secrets/fd_pg_backup_pgpass", "FD_DB_BACKUP_DIR": "/backups/daily", "FD_DB_BACKUP_KEEP": "14",
		dumpTimeoutEnv: "45m",
	} {
		if v, _ := bak.env(k); v != want {
			t.Errorf("db-backup 의 %s 가 %q 다 - %q 여야 한다", k, v, want)
		}
	}
	if got := bak.secretNames(); !slices.Equal(got, []string{"fd_pg_backup_pgpass"}) {
		t.Errorf("db-backup 의 시크릿이 %v 다 - 덤프 계정의 pgpass 하나여야 한다", got)
	}
	wantBaked(t, "db-backup", bak, "/usr/local/bin/fd-db-backup", "db-backup.sh")
	if src, _, _ := bak.mount("/backups"); src != migBackups {
		t.Errorf("db-backup 의 /backups(%q)가 migrate 의 것(%q)과 다르다 - 판올림 전 덤프와 매일 덤프는 한 자리의 뿌리 · 하위다", src, migBackups)
	}
	// 첨부 사본(덤프 뒤): 서버와 같은 원천(/data)을 읽기 전용으로 붙이고, 서버의 첨부 자리를 원천으로 읽는다.
	fdSrv := m.Services["flightdeck"]
	srvData, _, _ := fdSrv.mount("/data")
	if src, ro, ok := bak.mount("/data"); !ok || !ro || src != srvData {
		t.Errorf("db-backup 의 /data 가 (%q, ro=%v, %v) 다 - 서버의 /data(%q)를 읽기 전용으로 붙여야 첨부 사본을 뜬다", src, ro, ok, srvData)
	}
	attDir, _ := fdSrv.env("FD_ATTACH_DIR")
	if v, _ := bak.env("FD_DB_BACKUP_ATTACH_SRC"); v == "" || v != attDir {
		t.Errorf("db-backup 의 FD_DB_BACKUP_ATTACH_SRC(%q)가 서버의 FD_ATTACH_DIR(%q)와 다르다 - 같은 자리를 읽어야 한다", v, attDir)
	}
	// 판올림 전 덤프와 매일 덤프는 기한 설정 하나를 나눈다.
	if v, _ := mig.env(dumpTimeoutEnv); v != "45m" {
		t.Errorf("migrate 의 %s 가 %q 다 - db-backup 과 같은 값이어야 한다", dumpTimeoutEnv, v)
	}

	// 누가 무엇을 붙이나.
	for name, s := range m.Services {
		_, _, socket := s.mount("/var/run/postgresql")
		if want := name == "db" || name == "migrate" || name == "db-roles"; socket != want {
			t.Errorf("%s 의 소켓 볼륨 마운트가 %v 다 - 소켓(초사용자 trust)은 db · migrate · db-roles 만 붙인다", name, socket)
		}
		if _, _, b := s.mount("/backups"); b != (name == "migrate" || name == "db-backup") {
			t.Errorf("%s 의 /backups 마운트가 %v 다 - 덤프(원장 전체)는 migrate · db-backup 만 본다", name, b)
		}
		for _, leak := range []string{"PGPASSWORD", "POSTGRES_PASSWORD", "POSTGRES_HOST_AUTH_METHOD"} {
			if _, ok := s.env(leak); ok {
				t.Errorf("%s 에 %s 가 있다 - 비밀번호 · 인증 방식을 환경 변수로 넘기지 않는다", name, leak)
			}
		}
		if name != "db" && s.User != "1234:5678" {
			t.Errorf("%s 의 user 가 %q 다 - 모두 FD_UID:FD_GID 로 돈다(덤프 · 원장 파일의 주인)", name, s.User)
		}
	}
	for name, want := range map[string]string{"fd_pg_server_pgpass": "/etc/fdtest/server.pgpass", "fd_pg_backup_pgpass": "/etc/fdtest/backup.pgpass"} {
		if got := m.Secrets[name].File; got != want {
			t.Errorf("시크릿 %s 의 파일이 %q 다 - %q 여야 한다", name, got, want)
		}
	}
}

// TestComposePostgresImagesMatchTheTestServer 는 원장 DB · 계정 · 덤프의 postgres 이미지와 initdb 인자가 시험 DB(compose.test.yaml
// 의 pg-test)와 같은지 잰다. 원장의 주판을 올리는 사람이 시험 DB 만 올리면(또는 그 반대) pg_dump 가 더 높은 서버를 거절해 매일
// 덤프가 조용히 멈추고, 로케일 인자가 갈리면 시험이 잰 한글 검색이 운영 DB 에서 0건이 된다 - 그 자리가 여기서 빨갛다.
// ★ 셋은 한 이미지(pgLayerImage)를 같은 build 로 짓는다 - 그 주판은 deploy/Dockerfile 의 FROM 이다.
func TestComposePostgresImagesMatchTheTestServer(t *testing.T) {
	m := renderPG(t)
	test := mustRender(t, nil, nil, "compose.test.yaml").Services["pg-test"]
	if !strings.HasPrefix(test.Image, "postgres:") {
		t.Fatalf("pg-test 의 이미지가 %q 다", test.Image)
	}
	for _, name := range []string{"db", "db-roles", "db-backup"} {
		if got := m.Services[name].Image; got != pgLayerImage {
			t.Errorf("%s 의 이미지(%s)가 Postgres 겹의 이미지(%s)가 아니다 - 셋이 한 이미지를 쓴다", name, got, pgLayerImage)
		}
	}
	if from := pgLayerBase(t); from != test.Image {
		t.Errorf("Postgres 겹의 주판(deploy/Dockerfile 의 FROM %s)이 시험 DB 의 이미지(%s)와 다르다 - 같은 주판이어야 한다", from, test.Image)
	}
	want, _ := test.env("POSTGRES_INITDB_ARGS")
	got, _ := m.Services["db"].env("POSTGRES_INITDB_ARGS")
	if want == "" || !strings.HasPrefix(got, want+" ") {
		t.Fatalf("db 의 POSTGRES_INITDB_ARGS(%q)가 pg-test 의 인자(%q)로 시작하지 않는다 - 로케일 인자를 시험 DB 와 맞춘다", got, want)
	}
	for _, arg := range []string{"--lc-ctype=C.UTF-8", "--auth-local=trust", "--auth-host=scram-sha-256"} {
		if !slices.Contains(strings.Fields(got), arg) {
			t.Errorf("db 의 initdb 인자에 %s 가 없다", arg)
		}
	}
}

// TestComposePostgresNeedsItsHostPaths 는 호스트 자리 셋(시크릿 둘 · 덤프 자리)이 기본값 없이 필수인지 잰다. 기본값을 두면 그
// 자리는 늘 홈 안(서버가 FD_REPOS 로 읽는 자리)이 된다 - 비면 `up` 이 그 변수 이름을 대고 서야 한다.
func TestComposePostgresNeedsItsHostPaths(t *testing.T) {
	for _, drop := range []string{"FD_PG_SERVER_PGPASS_HOST", "FD_PG_BACKUP_PGPASS_HOST", "FD_BACKUP_HOST"} {
		env := pgLayerEnv()
		delete(env, drop)
		_, stderr, err := renderCompose(t, env, nil, "compose.yaml", "compose.postgres.yaml")
		if err == nil {
			t.Fatalf("%s 없이도 Postgres 겹이 렌더됐다 - 기본값 없는 필수 자리여야 한다", drop)
		}
		if !strings.Contains(stderr, drop) {
			t.Fatalf("%s 가 빠진 렌더의 오류가 그 이름을 안 댄다:\n%s", drop, stderr)
		}
	}
}

// TestDeploySettingsSitOutsideServerMounts 는 배포가 고른 것을 적는 선택 파일(composeEnvPath, README 의 꺼 둔 이름 .off 째)과
// 그 안에 적는 호스트 자리(pgpass 둘 · 덤프 자리)가 서버의 어느 마운트에도 안 걸리는지 잰다. 마운트는 렌더한 기본 · Postgres 겹
// 둘에서 읽는다(FD_REPOS 는 기본값 - 홈 전체).
//
// ★ 서버는 같은 uid 로 FD_REPOS 를 읽고 /data(~/.flightdeck)에 쓴다. 그 안의 pgpass · 덤프는 서버가 읽고, 그 안의 선택 파일은
// 서버가 고쳐 다음 갱신이 그 덮개 · 시크릿 자리를 믿는다 - 이 저장소가 한 번 밟은 자리다(선택 파일이 ~/.flightdeck 에 있었다).
// ★ README 의 값은 정본(README.ko.md)과 번역본을 둘 다 본다. fdc 정의가 같은 선택 파일을 보는지도 잰다 - 안내마다 자리가
// 갈리면 한쪽이 덮개를 뺀다.
func TestDeploySettingsSitOutsideServerMounts(t *testing.T) {
	root := pluginRoot(t)
	head := "{ cat <<'EOF'"
	for _, readme := range []string{"README.ko.md", "README.md"} {
		raw, err := os.ReadFile(filepath.Join(root, readme))
		if err != nil {
			t.Fatal(err)
		}
		body := string(raw)
		// fdc 는 fd setup · fd-update 와 같은 관문으로 시작하고(composeEnvGuard - 글자째), 같은 판정(composeEnvSel)으로 선택
		// 파일을 고른다. 꺼 둔 파일은 FDC_ENV 로만 대신 준다. 관문 뒤는 `|| return` 이다 - zsh 는 몸이 `if … fi && …` 로 끝난
		// 함수가 실패해도 부른 쪽 `set -e` 덩이를 안 세운다(TestREADMEProceduresStopWhole 이 zsh 로 잰다).
		_, fdc, ok := strings.Cut(body, "\nfdc() {\n")
		fdc, _, closed := strings.Cut(fdc, "\n}\n")
		if !ok || !closed {
			t.Fatalf("%s 에 fdc 정의(fdc() { … })가 없다", readme)
		}
		if !strings.HasPrefix(strings.TrimSpace(fdc), composeEnvGuard+" || return\n") {
			t.Errorf("%s 의 fdc 가 옛 자리 관문(composeEnvGuard)으로 시작하지 않는다:\n%s", readme, fdc)
		}
		if want := `COMPOSE_ENV_FILES="${FDC_ENV:-` + composeEnvSel + `}" docker compose "$@"`; !strings.HasSuffix(fdc, want) {
			t.Errorf("%s 의 fdc 가 선택 파일 %s 을 fd setup · fd-update 와 같은 판정으로 안 본다(%s)", readme, composeEnvPath, want)
		}
		// 준비 4 는 덮개 줄(아래 EOF 까지)에 SQLite 원장 선택 파일의 줄(계정 단계 줄)을 이어 꺼 둔 이름으로 쓴다.
		_, rest, ok := strings.Cut(body, head+"\n")
		block, tail, closed := strings.Cut(rest, "\nEOF\n")
		if !ok || !closed {
			t.Fatalf("%s 에 선택 파일을 쓰는 `%s` … EOF 가 없다", readme, head)
		}
		if redirect, _, _ := strings.Cut(tail, "\n```"); !strings.Contains("\n"+redirect+"\n", "\n} > "+composeEnvPath+".off\n") {
			t.Errorf("%s 의 준비 4 가 `} > %s.off` 로 꺼 둔 이름에 쓰지 않는다", readme, composeEnvPath)
		}
		set := map[string]string{}
		for _, ln := range strings.Split(block, "\n") {
			k, v, _ := strings.Cut(ln, "=")
			set[k] = v
		}
		// 어느 원장(db 컨테이너 · 두 볼륨의 이름)인지는 선택 파일에만 적는다 - 셸이 주면 관문이 선다(TestComposeEnvGuard).
		if set["FD_PG_INSTANCE"] != "flightdeck" {
			t.Errorf("%s 의 선택 파일이 배포 이름을 FD_PG_INSTANCE=%q 로 적는다 - 원장을 고르는 값은 이 파일 한 곳에 flightdeck 으로 적는다", readme, set["FD_PG_INSTANCE"])
		}
		if set["COMPOSE_FILE"] != "compose.yaml:compose.postgres.yaml" {
			t.Errorf("%s 의 선택 파일이 COMPOSE_FILE=%q 다 - 덮개를 얹어야 한다", readme, set["COMPOSE_FILE"])
		}
		env := map[string]string{"FD_UID": "1234", "FD_GID": "5678"}
		paths := []string{composeEnvPath, composeEnvPath + ".off"}
		for _, k := range []string{"FD_PG_SERVER_PGPASS_HOST", "FD_PG_BACKUP_PGPASS_HOST", "FD_BACKUP_HOST"} {
			v, ok := set[k]
			if !ok || v == "" {
				t.Fatalf("%s 의 선택 파일에 %s 가 없다 - 기본값이 없는 자리다", readme, k)
			}
			env[k] = v
			paths = append(paths, v)
		}
		for _, files := range [][]string{{"compose.yaml"}, {"compose.yaml", "compose.postgres.yaml"}} {
			for _, v := range mustRender(t, env, nil, files...).Services["flightdeck"].Volumes {
				if v.Type != "bind" {
					continue
				}
				for _, p := range paths {
					hostPath := filepath.Clean(strings.NewReplacer("~/", deployHome+"/", "$HOME/", deployHome+"/").Replace(p))
					if src := filepath.Clean(v.Source); hostPath == src || strings.HasPrefix(hostPath, src+"/") {
						t.Errorf("%s 의 자리 %s 가 서버 마운트 %s → %s(%v) 안이다 - 서버가 읽거나 고친다", readme, p, v.Source, v.Target, files)
					}
				}
			}
		}
	}
}

// pgHBATarget 은 db 컨테이너 안에서 접속 규칙 파일(deploy/pg_hba.conf)이 놓이는 자리다(deploy/Dockerfile · compose.postgres.yaml 의 db).
const pgHBATarget = "/etc/postgresql/fd_hba.conf"

// pgLayerImage 는 Postgres 겹의 셋(db · db-roles · db-backup)이 함께 짓고 쓰는 이미지다(compose.postgres.yaml).
const pgLayerImage = "flightdeck-pg:local"

// pgLayerDockerfile 은 deploy/Dockerfile 의 글자다.
func pgLayerDockerfile(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "deploy", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// pgLayerBase 는 Postgres 겹 이미지의 주판(deploy/Dockerfile 의 하나뿐인 FROM)이다.
func pgLayerBase(t *testing.T) string {
	t.Helper()
	from := regexp.MustCompile(`(?m)^FROM\s+(\S+)\s*$`).FindAllStringSubmatch(pgLayerDockerfile(t), -1)
	if len(from) != 1 {
		t.Fatalf("deploy/Dockerfile 의 FROM 이 %d 개다 - 하나여야 주판이 하나다", len(from))
	}
	return from[0][1]
}

// wantBaked 는 서비스 svc 가 Postgres 겹의 이미지를 deploy 에서 짓고, 컨테이너 자리 target 의 파일을 bind 하지 않고 그 이미지에
// 구운 deploy/<src> 로 받는지 잰다. 굽는 줄은 모드를 COPY 가 정한다(--chmod=0644) - 체크아웃의 umask 를 안 탄다.
func wantBaked(t *testing.T, name string, svc composeSvc, target, src string) {
	t.Helper()
	if svc.Image != pgLayerImage || svc.Build == nil || filepath.Clean(svc.Build.Context) != filepath.Join(pluginRoot(t), "deploy") {
		t.Errorf("%s 가 Postgres 겹의 이미지(%s, build deploy)로 안 뜬다: image %q build %+v", name, pgLayerImage, svc.Image, svc.Build)
	}
	if s, _, ok := svc.mount(target); ok {
		t.Errorf("%s 가 %s 를 %s 에서 붙인다 - 판 디렉토리가 지워지면 원천이 없다, 이미지에 굽는다", name, target, s)
	}
	if line := "COPY --chmod=0644 " + src + " " + target; !slices.Contains(strings.Split(pgLayerDockerfile(t), "\n"), line) {
		t.Errorf("deploy/Dockerfile 에 `%s` 가 없다 - %s 의 %s 가 그 이미지에 0644 로 있어야 한다", line, name, target)
	}
}

// TestComposeServicesDoNotBindThePluginDirectory 는 렌더한 두 compose(기본 · Postgres 겹)의 어느 서비스도 플러그인 디렉토리(compose
// 를 부르는 판 디렉토리) 아래를 bind 하지 않고, 시크릿 파일도 그 아래에 두지 않는지 잰다.
//
// ★ 이 시험이 없어서 난 일: db 가 ./deploy/pg_hba.conf 를 판 디렉토리에서 bind 했다. 갱신 뒤 정리가 옛 판 디렉토리를 지우면
//
//	restart: unless-stopped 인 db 가 재부팅 · 크래시 뒤 원천 없는 마운트로 다시 뜨지 못한다 - 원장 DB 가 안 뜨면 서버도 안 뜬다.
//	이미지는 컨테이너가 붙드는 동안 남는다(그 이미지로 디렉토리 없이 뜨는 것은 TestPGHBARejectsSuperuserOverTCP 가 잰다).
func TestComposeServicesDoNotBindThePluginDirectory(t *testing.T) {
	root := pluginRoot(t)
	under := func(p string) bool {
		p = filepath.Clean(p)
		return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
	}
	for _, files := range [][]string{{"compose.yaml"}, {"compose.yaml", "compose.postgres.yaml"}} {
		m := mustRender(t, pgLayerEnv(), nil, files...)
		binds := 0
		for _, name := range m.serviceNames() {
			for _, v := range m.Services[name].Volumes {
				if v.Type != "bind" {
					continue
				}
				binds++
				if under(v.Source) {
					t.Errorf("%v 의 %s 가 판 디렉토리 아래 %s 를 %s 에 붙인다 - 이미지에 굽는다", files, name, v.Source, v.Target)
				}
			}
		}
		if binds == 0 {
			t.Fatalf("%v 에서 bind 를 하나도 못 읽었다 - 렌더의 모양이 바뀌었다(서버의 /data 는 bind 다)", files)
		}
		for name, sec := range m.Secrets {
			if sec.File != "" && under(sec.File) {
				t.Errorf("%v 의 시크릿 %s 가 판 디렉토리 아래 %s 다", files, name, sec.File)
			}
		}
	}
}

// TestComposeEnvGuard 는 기동 · 갱신 · fdc 가 함께 쓰는 선택 파일 관문(composeEnvGuard)을 셸로 돌려, 서는 갈래(옛 자리의 선택 파일 ·
// 셸이 준 FD_PG_INSTANCE · FD_PG_DATABASE - 빈 값도)와 지나는 갈래를 잰다.
//
// ★ 셸 값은 선택 파일보다 먼저다. 한 셸에서 준 배포 이름으로 옮기고 그 값이 빠진 새 셸에서 이어 띄우면 다른 볼륨(빈 원장)을
//
//	고른다 - 그래서 어느 원장인지는 선택 파일에만 두고, 셸이 주면 같은 값이어도 선다(`+x` 는 빈 값도 잡는다).
func TestComposeEnvGuard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   []string
		old   bool
		stops bool
	}{
		{"아무것도 없으면 지난다", nil, false, false},
		{"옛 자리에 선택 파일이 있다", nil, true, true},
		{"셸이 FD_PG_INSTANCE 를 준다", []string{"FD_PG_INSTANCE=flightdeck"}, false, true},
		{"셸이 빈 FD_PG_INSTANCE 를 준다", []string{"FD_PG_INSTANCE="}, false, true},
		{"셸이 FD_PG_DATABASE 를 준다", []string{"FD_PG_DATABASE=flightdeck"}, false, true},
		{"다른 FD_PG_ 값은 지난다", []string{"FD_PG_SERVER_USER=fd_server"}, false, false},
		{"셸이 FD_PUBLISH_ADDR 를 준다", []string{"FD_PUBLISH_ADDR=127.0.0.1:7420"}, false, true},
		{"셸이 빈 FD_PUBLISH_ADDR 를 준다", []string{"FD_PUBLISH_ADDR="}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.old {
				if err := os.MkdirAll(filepath.Join(home, ".flightdeck"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, ".flightdeck", "compose.env"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", "-c", composeEnvGuard+" && echo 지났다")
			cmd.Env = append([]string{"HOME=" + home, "PATH=/usr/bin:/bin"}, tc.env...)
			out, err := cmd.CombinedOutput()
			if passed := err == nil && strings.Contains(string(out), "지났다"); passed == tc.stops {
				t.Fatalf("관문이 %s(섰다=%v):\n%s", map[bool]string{true: "서야 하는데 지났다", false: "지나야 하는데 섰다"}[tc.stops], !passed, out)
			}
			want := "README 「Postgres 로 띄우기」"
			if strings.HasPrefix(strings.Join(tc.env, " "), "FD_PUBLISH_ADDR=") {
				want = "unset FD_PUBLISH_ADDR 뒤 다시 돌린다 (README 「계정 단계로 옮기기」)"
			}
			if tc.stops && !strings.Contains(string(out), want) {
				t.Errorf("선 관문이 처방(README 자리)을 안 냈다:\n%s", out)
			}
		})
	}
}

// TestPGPrepGuardNamesOnlyWhatIsMissing 은 fd setup 의 도커 기동이 문 Postgres 준비 관문(pgPrepGuard)을 셸로 돌려, 준비가 덜 된
// 상태마다 빠진 것만 대고 서며(있는 것은 대지 않는다) 다 됐으면 지나는지, 그리고 어느 갈래에서도 pgpass 를 쓰지 않는지 잰다.
//
// ★ 준비 블록을 통째로 내면 pgpass 하나만 빠진 기계에서 사람이 그 블록을 다시 돌려 있는 pgpass 를 새 비밀번호로 덮는다 - db 의
// 계정 비밀번호와 어긋나 서버 · 덤프가 못 붙는다.
func TestPGPrepGuardNamesOnlyWhatIsMissing(t *testing.T) {
	type state struct{ sel, offOnly, vols, net, server, backup, dumps bool }
	all := state{true, false, true, true, true, true, true}
	for _, tc := range []struct {
		name string
		st   state
		want []string // 대야 할 것
		not  []string // 대면 안 되는 것
	}{
		{"다 됐다", all, nil, nil},
		{"아무것도 없다", state{}, []string{"선택 파일", "-pgdata", "-pgrun", "망 flightdeck-net", "FD_PG_SERVER_PGPASS_HOST= 줄", "FD_BACKUP_HOST= 줄"}, nil},
		{"꺼 둔 선택 파일만 있다", state{offOnly: true, vols: true, net: true}, []string{"mv -n"}, []string{"docker volume create", "docker network create"}},
		{"볼륨만 없다", state{true, false, false, true, true, true, true}, []string{"docker volume create fdx-pgdata", "docker volume create fdx-pgrun"}, []string{"PGPASS", "선택 파일 ", "docker network create"}},
		{"망만 없다", state{true, false, true, false, true, true, true}, []string{"망 fdx-net(docker network create fdx-net)"}, []string{"PGPASS", "선택 파일 ", "docker volume create"}},
		{"덤프 계정 pgpass 만 없다", state{true, false, true, true, true, false, true}, []string{"FD_PG_BACKUP_PGPASS_HOST 의 "}, []string{"FD_PG_SERVER_PGPASS_HOST", "docker volume create", "docker network create"}},
		{"덤프 자리만 없다", state{true, false, true, true, true, true, false}, []string{"FD_BACKUP_HOST 의 "}, []string{"PGPASS", "docker volume create", "docker network create"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, bin := t.TempDir(), t.TempDir()
			etc := filepath.Join(dir, "etc")
			if err := os.MkdirAll(etc, 0o700); err != nil {
				t.Fatal(err)
			}
			server, backup, dumps := filepath.Join(etc, "server.pgpass"), filepath.Join(etc, "backup.pgpass"), filepath.Join(dir, "dumps")
			sel := "COMPOSE_FILE=compose.yaml:compose.postgres.yaml\nFD_PG_INSTANCE=fdx\nFD_PG_SERVER_PGPASS_HOST=" + server +
				"\nFD_PG_BACKUP_PGPASS_HOST=" + backup + "\nFD_BACKUP_HOST=" + dumps + "\n"
			on := filepath.Join(etc, "compose.env")
			if tc.st.sel {
				mustWrite(t, on, sel)
			}
			if tc.st.offOnly {
				mustWrite(t, on+".off", sel)
			}
			for _, f := range []struct {
				ok   bool
				path string
			}{{tc.st.server, server}, {tc.st.backup, backup}} {
				if f.ok {
					mustWrite(t, f.path, "db:5432:flightdeck:u:secret\n")
				}
			}
			if tc.st.dumps {
				if err := os.Mkdir(dumps, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// 대역 docker: 볼륨 조회는 vols, 망 조회는 net 일 때만 성공한다(그 밖의 부름은 실패한다).
			rc := map[bool]string{true: "0", false: "1"}
			linkTool(t, filepath.Join(bin, "docker"), "#!/bin/sh\ncase \"$1 $2\" in\n'volume inspect') exit "+rc[tc.st.vols]+" ;;\n"+
				"'network inspect') exit "+rc[tc.st.net]+" ;;\nesac\nexit 9\n")
			cmd := exec.Command("sh", "-c", strings.ReplaceAll(pgPrepGuard, composeEnvPath, on)+" && echo 지났다")
			cmd.Env = []string{"HOME=" + dir, "PATH=" + bin + ":/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			passed := err == nil && strings.Contains(string(out), "지났다")
			if passed != (tc.want == nil) {
				t.Fatalf("관문이 %v 로 끝났다(지날 것 %v):\n%s", passed, tc.want == nil, out)
			}
			for _, w := range tc.want {
				if !strings.Contains(string(out), w) {
					t.Errorf("빠진 것 %q 를 대지 않았다:\n%s", w, out)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(string(out), n) {
					t.Errorf("있는 것 %q 를 댔다:\n%s", n, out)
				}
			}
			if tc.want != nil && !strings.Contains(string(out), "README 「Postgres 로 띄우기」") {
				t.Errorf("선 관문이 README 자리를 안 냈다:\n%s", out)
			}
			for _, f := range []string{server, backup} {
				if b, err := os.ReadFile(f); err == nil && string(b) != "db:5432:flightdeck:u:secret\n" {
					t.Errorf("관문이 pgpass %s 를 고쳤다: %q", f, b)
				} else if err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
		})
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestComposePostgresNamesFollowOneInstance 는 db 컨테이너와 두 external 볼륨의 이름이 배포 이름(FD_PG_INSTANCE) 하나를 따라
// 함께 바뀌는지 잰다.
//
// ★ 컨테이너 이름이 고정이어야 판이 다른 두 디렉토리가 한 데이터 볼륨에 postmaster 둘을 못 띄운다(둘째가 이름 충돌로 선다).
// ★ 볼륨이 프로젝트 밖의 고정 이름 external 이어야 판마다 디렉토리가 달라도 같은 원장이고 `down -v` 가 못 지운다.
// ★ 셋이 한 값에서 나와야 예행(다른 배포 이름)이 운영 원장 볼륨 · 소켓에 붙지 않고, 하나만 바꿔 이름이 다른 두 db 가 한
// 볼륨에 붙는 일이 없다.
// ★ 서비스가 붙는 망도 같은 값에서 나오는 프로젝트 밖의 고정 이름 external 이다 - 판마다 디렉토리가 달라도 같은 망 · 같은 게이트웨이라
// FD_TLS=proxy 의 신뢰 주소(망 게이트웨이)가 갱신에 안 어긋나고, 예행은 운영과 다른 망에 붙는다. 서비스마다 다른 망을 고르지 않는다.
func TestComposePostgresNamesFollowOneInstance(t *testing.T) {
	for _, inst := range []string{"", "fdrehearsal"} {
		env, want := pgLayerEnv(), "flightdeck"
		if inst != "" {
			env["FD_PG_INSTANCE"], want = inst, inst
		}
		m := mustRender(t, env, nil, "compose.yaml", "compose.postgres.yaml")
		if got := m.Services["db"].ContainerName; got != want+"-db" {
			t.Errorf("FD_PG_INSTANCE=%q 에서 db 의 container_name 이 %q 다 - %s-db 여야 한다", inst, got, want)
		}
		for _, name := range []string{"pgdata", "pgrun"} {
			if v, ok := m.Volumes[name]; !ok || !v.External || v.Name != want+"-"+name {
				t.Errorf("FD_PG_INSTANCE=%q 에서 볼륨 %s 가 %+v 다 - 이름 %s-%s 의 external 이어야 한다", inst, name, v, want, name)
			}
		}
		if n, ok := m.Networks["default"]; len(m.Networks) != 1 || !ok || !n.External || n.Name != want+"-net" {
			t.Errorf("FD_PG_INSTANCE=%q 에서 망이 %+v 다 - 기본 망 하나가 이름 %s-net 의 external 이어야 한다", inst, m.Networks, want)
		}
		raw, _, err := renderComposeJSON(t, env, nil, "compose.yaml", "compose.postgres.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var svcNets struct {
			Services map[string]struct {
				Networks map[string]any `json:"networks"`
			} `json:"services"`
		}
		if err := json.Unmarshal(raw, &svcNets); err != nil {
			t.Fatal(err)
		}
		for name, svc := range svcNets.Services {
			if _, ok := svc.Networks["default"]; len(svc.Networks) != 1 || !ok {
				t.Errorf("FD_PG_INSTANCE=%q 에서 서비스 %s 의 망이 %v 다 - 기본 망 하나여야 한다", inst, name, svc.Networks)
			}
		}
	}
}

// TestPostgresClientMatchesTheLedgerServer 는 서버 이미지(server/Dockerfile 의 마지막 단)가 원장 DB 와 같거나 높은 큰 판의
// psql · pg_dump · pg_restore 를 갖는지 잰다. 낮으면 `fd migrate` 의 판올림 전 덤프가 서버 판을 거절해 판을 못 올린다.
func TestPostgresClientMatchesTheLedgerServer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "server", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	stages := regexp.MustCompile(`(?m)^FROM\s`).Split(string(raw), -1)
	runtime := stages[len(stages)-1]
	pkg := regexp.MustCompile(`(?m)^RUN apk add --no-cache .*\bpostgresql(\d+)-client\b`).FindStringSubmatch(runtime)
	if pkg == nil {
		t.Fatal("서버 이미지의 마지막 단에 `apk add … postgresqlNN-client` 가 없다 - 판올림 전 덤프 · 되돌리기 · 되살리기가 그 도구를 쓴다")
	}
	client, _ := strconv.Atoi(pkg[1])
	image := pgLayerBase(t)
	server, err := strconv.Atoi(strings.SplitN(strings.TrimPrefix(image, "postgres:"), ".", 2)[0])
	if err != nil {
		t.Fatalf("db 이미지 %q 에서 큰 판을 못 읽었다", image)
	}
	if client < server {
		t.Fatalf("서버 이미지의 Postgres 도구가 %d 판이고 원장 DB 가 %d 판이다 - pg_dump 는 자기보다 높은 서버를 거절한다", client, server)
	}
}

// ── deploy/db-roles.sh ─────────────────────────────────────────────────────────

func dbRolesScript(t *testing.T) string {
	t.Helper()
	p := filepath.Join(pluginRoot(t), "deploy", "db-roles.sh")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("db-roles 스크립트가 없다: %v", err)
	}
	return p
}

// runDBRoles 는 스크립트를 env 만 준 채(이 프로세스의 환경을 안 물려준다) 돌리고 출력 둘과 종료 코드를 낸다.
func runDBRoles(t *testing.T, env []string, args ...string) (stdout, stderr string, rc int) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{dbRolesScript(t)}, args...)...)
	cmd.Env = env
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("db-roles 를 못 돌렸다: %v", err)
		}
		rc = ee.ExitCode()
	}
	return out.String(), errb.String(), rc
}

func writePgpass(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestDBRolesPgpassReadsOnlyTheCommonForm 은 password 동작이 libpq 와 pgx 가 똑같이 읽는 꼴만 받고, 두 라이브러리처럼 맞는 첫
// 줄을 고르는지 잰다. 어긋난 줄은 고른 줄이 아니어도 거절한다 - 읽는 쪽마다 다른 줄을 고를 수 있는 파일이기 때문이다.
//
// 어긋난 줄은 파일 · 줄 번호로 대고 그 줄의 값(비밀번호일 수 있다)은 안 낸다 - 어긋난 줄의 값에 Secret 을 심어 잰다.
func TestDBRolesPgpassReadsOnlyTheCommonForm(t *testing.T) {
	env := []string{"PATH=" + os.Getenv("PATH"), "PGDATABASE=flightdeck"}
	for _, c := range []struct {
		name, body, user, want string
		rc, badLine            int
	}{
		{"맞는 첫 줄", "# 주석\n\ndb:5432:flightdeck:fd_server:Pa$$w0rd!*\ndb:5432:flightdeck:fd_server:second\n", "fd_server", "Pa$$w0rd!*", 0, 0},
		{"별표는 아무 값", "*:*:*:fd_backup:bk\n", "fd_backup", "bk", 0, 0},
		{"다른 DB 줄은 안 고른다", "db:5432:other:fd_server:x\n", "fd_server", "", 3, 0},
		{"칸 여섯(비밀번호의 콜론)", "db:5432:flightdeck:fd_server:Secret:b\n", "fd_server", "", 1, 1},
		{"공백", "db:5432:flightdeck:fd_server:Secret b\n", "fd_server", "", 1, 1},
		{"앞 공백 주석", " # Secret\ndb:5432:flightdeck:fd_server:x\n", "fd_server", "", 1, 1},
		{"CR", "db:5432:flightdeck:fd_server:Secret\r\n", "fd_server", "", 1, 1},
		{"역빗금", `db:5432:flightdeck:fd_server:Secret\:b` + "\n", "fd_server", "", 1, 1},
		{"빈 비밀번호", "db:5432:flightdeck:fd_server:\n", "fd_server", "", 1, 1},
		{"ASCII 밖", "db:5432:flightdeck:fd_server:Secret비밀\n", "fd_server", "", 1, 1},
		{"고르지 않은 줄의 어긋남", "db:5432:flightdeck:fd_server:ok\nSecret line\n", "fd_server", "", 1, 2},
	} {
		p := writePgpass(t, c.body, 0o600)
		out, stderr, rc := runDBRoles(t, env, "password", p, c.user)
		if rc != c.rc || strings.TrimSuffix(out, "\n") != c.want {
			t.Errorf("%s: rc=%d 출력=%q, 기대 rc=%d 출력=%q\n%s", c.name, rc, out, c.rc, c.want, stderr)
		}
		if c.badLine > 0 && !strings.Contains(stderr, p+":"+strconv.Itoa(c.badLine)+":") {
			t.Errorf("%s: 오류가 %s:%d 를 안 댄다: %q", c.name, p, c.badLine, stderr)
		}
		if strings.Contains(stderr, "Secret") {
			t.Errorf("%s: 오류에 어긋난 줄의 값이 실렸다: %q", c.name, stderr)
		}
	}
}

// fakePsql 은 받은 인자를 한 줄에 하나씩, 표준 입력을 그대로 적고 FAKE_PSQL_RC 로 끝난다.
const fakePsql = `#!/bin/sh
for a in "$@"; do printf '%s\n' "$a"; done > "$FAKE_PSQL_DIR/argv"
cat > "$FAKE_PSQL_DIR/stdin"
env > "$FAKE_PSQL_DIR/env"
exit "${FAKE_PSQL_RC:-0}"
`

type dbRolesRig struct {
	t                *testing.T
	dir              string
	srvFile, bakFile string
	srvPass, bakPass string
	base             map[string]string
}

func newDBRolesRig(t *testing.T) *dbRolesRig {
	t.Helper()
	r := &dbRolesRig{t: t, dir: t.TempDir(), srvPass: "Srv-0123456789abcdef", bakPass: "Bak-fedcba9876543210"}
	bin := filepath.Join(r.dir, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	linkTool(t, filepath.Join(bin, "psql"), fakePsql)
	r.srvFile = writePgpass(t, "db:5432:flightdeck:fd_server:"+r.srvPass+"\n", 0o600)
	r.bakFile = writePgpass(t, "db:5432:flightdeck:fd_backup:"+r.bakPass+"\n", 0o600)
	r.base = map[string]string{
		"PATH": bin + ":" + os.Getenv("PATH"), "FAKE_PSQL_DIR": r.dir,
		"PGHOST": "/var/run/postgresql", "PGPORT": "5432", "PGUSER": "postgres", "PGDATABASE": "flightdeck",
		"FD_PG_SERVER_USER": "fd_server", "FD_PG_BACKUP_USER": "fd_backup",
		"FD_PG_SERVER_PGPASS": r.srvFile, "FD_PG_BACKUP_PGPASS": r.bakFile,
	}
	return r
}

func (r *dbRolesRig) run(over map[string]string) (string, string, int) {
	r.t.Helper()
	_ = os.Remove(filepath.Join(r.dir, "argv"))
	var env []string
	for k, v := range r.base {
		if o, ok := over[k]; ok {
			v = o
		}
		env = append(env, k+"="+v)
	}
	return runDBRoles(r.t, env)
}

func (r *dbRolesRig) read(name string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, name))
	if err != nil {
		r.t.Fatalf("가짜 psql 의 %s 가 없다(psql 이 안 불렸다): %v", name, err)
	}
	return string(b)
}

// TestDBRolesKeepsPasswordsOutOfArgvAndEnv 는 계정 맞추기가 psql 을 부를 때 비밀번호를 인자 · 환경 변수 · SQL 본문 어디에도
// 싣지 않고(psql 이 역따옴표로 이 스크립트의 password 동작을 불러 받는다), 한 트랜잭션 안에서 만들기 · 멤버십 · 재기 · 비밀번호를
// 하는지 잰다. 실제 서버에서의 동작(거절 갈래 포함)은 dbroles_pg_test.go 가 이 스크립트를 시험 PG 클러스터에 그대로 돌려 잰다
// - 여기는 psql 에 넘기는 모양이다.
func TestDBRolesKeepsPasswordsOutOfArgvAndEnv(t *testing.T) {
	r := newDBRolesRig(t)
	out, stderr, rc := r.run(nil)
	if rc != 0 || !strings.Contains(out, "맞췄다") {
		t.Fatalf("rc=%d out=%q\n%s", rc, out, stderr)
	}
	argv, env, sql := r.read("argv"), r.read("env"), r.read("stdin")
	for _, pw := range []string{r.srvPass, r.bakPass} {
		for what, s := range map[string]string{"인자": argv, "환경 변수": env, "SQL 본문": sql, "출력": out + stderr} {
			if strings.Contains(s, pw) {
				t.Errorf("비밀번호가 psql 의 %s 에 실렸다", what)
			}
		}
	}
	mustContain(t, "psql 인자", argv, "-X\n", "ON_ERROR_STOP=1\n", "--no-password\n", "srv=fd_server\n", "bak=fd_backup\n",
		"srv_file="+r.srvFile+"\n", "bak_file="+r.bakFile+"\n", "self="+dbRolesScript(t)+"\n")
	mustContain(t, "SQL 본문", sql,
		"\\set srv_pw `sh :'self' password :'srv_file' :'srv'`",
		"\\set bak_pw `sh :'self' password :'bak_file' :'bak'`",
		"BEGIN;", "GRANT fd_app TO :\"srv\";", "GRANT pg_read_all_data TO :\"bak\";",
		"RAISE EXCEPTION 'pgpass 파일에서 비밀번호를 못 읽었다'",
		"ALTER ROLE :\"srv\" PASSWORD :'srv_pw';", "ALTER ROLE :\"bak\" PASSWORD :'bak_pw';", "COMMIT;")
	if strings.Index(sql, "RAISE EXCEPTION '접속 계정이") > strings.Index(sql, "ALTER ROLE :\"srv\" PASSWORD") {
		t.Error("계정을 재기 전에 비밀번호를 둔다 - 어긋난 계정에 비밀번호를 주지 않는다")
	}
	// psql 이 실패하면 스크립트도 실패한다.
	r.base["FAKE_PSQL_RC"] = "3"
	if _, _, rc := r.run(nil); rc != 1 {
		t.Errorf("psql 이 3 으로 끝났는데 스크립트가 rc=%d 다 - 1 이어야 한다", rc)
	}
}

// TestDBRolesRefusesBadSettings 는 psql 을 부르기 전에 설정을 거절하는 갈래(rc 2)를 잰다. 거절하면 psql 이 안 불린다.
func TestDBRolesRefusesBadSettings(t *testing.T) {
	r := newDBRolesRig(t)
	loose := writePgpass(t, "db:5432:flightdeck:fd_backup:x\n", 0o640)
	other := writePgpass(t, "db:5432:flightdeck:someone:x\n", 0o600)
	for _, c := range []struct {
		name string
		over map[string]string
		want string
	}{
		{"같은 계정", map[string]string{"FD_PG_BACKUP_USER": "fd_server"}, "서버 계정과 덤프 계정이 같다"},
		{"초사용자 이름", map[string]string{"FD_PG_SERVER_USER": "postgres"}, "계정 이름으로 못 쓴다"},
		{"묶음 역할 이름", map[string]string{"FD_PG_BACKUP_USER": "fd_app"}, "계정 이름으로 못 쓴다"},
		{"예약 접두", map[string]string{"FD_PG_BACKUP_USER": "pg_x"}, "계정 이름으로 못 쓴다"},
		{"따옴표가 필요한 이름", map[string]string{"FD_PG_SERVER_USER": "Fd-Server"}, "소문자 · 숫자 · _ 만"},
		{"DB 이름", map[string]string{"PGDATABASE": "a:b"}, "소문자 · 숫자 · _ 만"},
		{"남에게 열린 pgpass", map[string]string{"FD_PG_BACKUP_PGPASS": loose}, "0600 이어야 한다"},
		{"맞는 줄이 없다", map[string]string{"FD_PG_SERVER_PGPASS": other}, "맞는 줄이 없다"},
		{"없는 파일", map[string]string{"FD_PG_SERVER_PGPASS": filepath.Join(r.dir, "none")}, "못 읽는다"},
	} {
		out, stderr, rc := r.run(c.over)
		if rc != 2 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: rc=%d stderr=%q out=%q - rc 2 와 %q 가 기대다", c.name, rc, stderr, out, c.want)
		}
		if _, err := os.Stat(filepath.Join(r.dir, "argv")); err == nil {
			t.Errorf("%s: 설정을 거절하고도 psql 을 불렀다", c.name)
		}
	}
}

// TestPostgresIsJudgedByTheOverlayLine 은 README 「Postgres 원장」 의 절차 덩이가 「선택 파일이 Postgres 원장을 고르게 켜졌는가」를
// 선택 파일이 **있다**는 것이 아니라 그 파일의 덮개 줄(composeEnvPG - COMPOSE_FILE 줄의 compose.postgres.yaml)로 잰다는 것이다. 이 판의
// 덮개는 비었지만 그 줄은 준비 4 가 적고 옛 판 설치본(되돌리기 배포)이 그 줄로 Postgres 를 고른다. 도는 서버의 인증 단계를 셸로
// 실을지(composeAuthCarry)도 README 의 fdwhere 와 fd-update 의 올리기가 한 글자다. fd-update 는 덮개 줄로 가르지 않는다 - 도는
// 서버의 원장과 다음 렌더를 맞댄다(TestUpdateSkillChainRunsInEveryShell).
//
// ★ SQLite 원장도 선택 파일을 쓴다 - 「계정 단계로 옮기기」 6 의 FD_AUTH=accounts 줄(덮개 줄 없이). 파일의 있음으로 재면 업그레이드가
// 「켜져 있는데 표지가 없다」로 선다. 셸 값은 빈 값도 선택 파일보다 먼저라, 도는 서버의 값을 늘 실으면 파일에 고쳐 적은 단계를 옛
// 값이 이긴다.
// ★ compose 에 선택 파일을 줄지(composeEnvSel)는 따로다 - 그것은 「파일이 있다」다. 바꾼 뒤의 확인(mv 뒤 `[ -e "$on" ]`)도 판정이
// 아니라 남는다.
// readmeOverlayJudges 는 README 한 판의 「Postgres 원장」 절에서 덮개 줄(composeEnvPG)로 가르는 자리 수다 - 업그레이드 덩이 셋(켜졌는데
// 표지가 없다 · 2-6 · 켜기)과 켜기 전에 섰을 때 덩이 둘(가 · 나).
const readmeOverlayJudges = 5

func TestPostgresIsJudgedByTheOverlayLine(t *testing.T) {
	root := pluginRoot(t)
	existJudge := regexp.MustCompile(`if !? ?\[ !? ?-e ("\$on"|` + regexp.QuoteMeta(composeEnvPath) + `) \]|\[ !? ?-e ("\$on"|` + regexp.QuoteMeta(composeEnvPath) + `) \] (\|\||&&)`)
	for _, sec := range []struct{ readme, head string }{{"README.ko.md", "\n## Postgres 원장\n"}, {"README.md", "\n## Postgres ledger\n"}} {
		text, _ := pasteSection(t, sec.readme, sec.head, 8)
		if m := existJudge.FindAllString(strings.ReplaceAll(text, composeEnvSel, ""), -1); len(m) != 0 {
			t.Errorf("%s 의 %q 절이 선택 파일의 있음으로 판정한다(덮개 줄 composeEnvPG 로 잰다): %q", sec.readme, strings.TrimSpace(sec.head), m)
		}
		if n := strings.Count(text, composeEnvPG+` "$on"`) + strings.Count(text, composeEnvPG+" "+composeEnvPath); n < readmeOverlayJudges {
			t.Errorf("%s 의 덮개 줄 판정이 %d 곳이다 - %d 곳이어야 한다", sec.readme, n, readmeOverlayJudges)
		}
		_, fdwhere, _ := strings.Cut(text, "\nfdwhere() {\n")
		fdwhere, _, _ = strings.Cut(fdwhere, "\n}\n")
		if !strings.Contains(fdwhere, composeAuthCarry) || strings.Count(text, `FD_AUTH="$fdauth"`) != 1 {
			t.Errorf("%s 의 fdwhere 가 도는 서버의 인증 단계를 composeAuthCarry 한 자리로만 싣지 않는다:\n%s", sec.readme, fdwhere)
		}
	}
	for _, f := range []string{"SKILL.ko.md", "SKILL.md"} {
		raw, err := os.ReadFile(filepath.Join(root, "skills", "fd-update", f))
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if m := existJudge.FindAllString(strings.ReplaceAll(text, composeEnvSel, ""), -1); len(m) != 0 {
			t.Errorf("fd-update/%s 가 선택 파일의 있음으로 판정한다: %q", f, m)
		}
		if strings.Contains(text, composeEnvPG) {
			t.Errorf("fd-update/%s 가 덮개 줄로 원장을 가른다 - 이 판의 compose 는 Postgres 배치 하나다: 도는 서버의 원장과 다음 렌더를 맞댄다", f)
		}
		// ★ 인증 단계는 맞대기 렌더 **앞에서** 한 번 정한다(composeAuthCarry 한 자리) - 내리기 전의 렌더(deploy-diff 가 도는 컨테이너와
		//   맞댄다), 그 맞대기를 도는 flightdeck 일회 컨테이너, 올리기가 같은 머리(토큰 · UID/GID · 선택 파일)와 같은 단계로 돈다. 다르면
		//   맞댄 설정 · 인증서를 읽은 사용자와 뜨는 설정 · 사용자가 갈린다.
		chain := updateChain(t, f)
		carry, head := composeAuthCarry+" && fddbc=", `FD_TOKEN="$fdtok" FD_UID=$(id -u) FD_GID=$(id -g) `+composeCmd
		render, diff, up := strings.Index(chain, head+" config --format json)"), strings.Index(chain, head+" "+deployDiffArgs+")"), strings.Index(chain, "{ "+head+" up -d --build ")
		if c := strings.Index(chain, carry); c < 0 || render < c || diff < render || up < diff || strings.Count(chain, head) != 3 || strings.Count(text, `FD_AUTH="$fdauth"`) != 1 {
			t.Errorf("fd-update/%s 의 맞대기 렌더 · 맞대기 · 올리기가 composeAuthCarry 한 자리 뒤에서 같은 머리로 돌지 않는다(단계 %d · 렌더 %d · 맞대기 %d · 올리기 %d)", f, c, render, diff, up)
		}
	}
}

// composePort 는 렌더한 게시 하나다.
type composePort struct {
	HostIP    string `json:"host_ip"`
	Target    int    `json:"target"`
	Published string `json:"published"`
	Protocol  string `json:"protocol"`
}

// TestComposePublishAddr 는 서버 포트의 게시 주소(FD_PUBLISH_ADDR)를 렌더한 설정으로 잰다: 안 주거나 빈 값이면 지금 동작(모든
// 인터페이스의 7420) 그대로이고, 주면 그 주소 하나에 묶인다. Postgres 덮개를 얹어도 같다(덮개는 서버의 게시를 안 건드린다).
//
// ★ FD_TLS=proxy 배치는 이 값으로 게시를 루프백에 묶어 직행 길을 닫는다(README 「계정 단계로 옮기기」 1). 기본값이 바뀌면 기존
// 배치가 갱신 한 번에 말없이 다른 주소에 열리거나 닫힌다.
func TestComposePublishAddr(t *testing.T) {
	all := composePort{Target: 7420, Published: "7420", Protocol: "tcp"}
	loop := composePort{HostIP: "127.0.0.1", Target: 7420, Published: "7420", Protocol: "tcp"}
	for _, files := range [][]string{{"compose.yaml"}, {"compose.yaml", "compose.postgres.yaml"}} {
		for _, tc := range []struct {
			name string
			addr *string
			want composePort
		}{
			{"안 주면 모든 인터페이스", nil, all},
			{"빈 값도 모든 인터페이스", new(string), all},
			{"루프백에 묶는다", ptr("127.0.0.1:7420"), loop},
		} {
			t.Run(strings.Join(files, "+")+"/"+tc.name, func(t *testing.T) {
				env := pgLayerEnv()
				if tc.addr != nil {
					env["FD_PUBLISH_ADDR"] = *tc.addr
				}
				m := mustRender(t, env, nil, files...)
				srv := m.Services["flightdeck"]
				if len(srv.Ports) != 1 {
					t.Fatalf("서버의 게시가 %d 개다(%s) - 하나여야 한다", len(srv.Ports), srv.Ports)
				}
				var got composePort
				if err := json.Unmarshal(srv.Ports[0], &got); err != nil {
					t.Fatal(err)
				}
				if got != tc.want {
					t.Fatalf("FD_PUBLISH_ADDR=%v 의 게시가 %+v 다 - %+v 여야 한다", tc.addr, got, tc.want)
				}
				for name, svc := range m.Services {
					if name != "flightdeck" && len(svc.Ports) != 0 {
						t.Errorf("%s 가 포트를 낸다(%s) - 게시는 서버 하나다", name, svc.Ports)
					}
				}
			})
		}
	}
}

// TestComposeTLSFilesOverlay 는 FD_TLS=files 의 인증서 자리(덮개 compose.tls.yaml)를 렌더로 잰다: 서버 하나에만 /tls 를 읽기 전용으로
// 붙이고, 없는 원천을 만들지 않으며(create_host_path: false - 맥의 VM 이 공유 안 된 자리에 빈 폴더를 붙이지 않게), 원본과 대상이
// 달라 fdrepos · /fd-update 가 저장소 슬롯으로 읽지 않는다. 덮개를 얹고 FD_TLS_HOST 를 비우면 그 이름을 대고 선다. 덮개 말고는
// 렌더가 그대로다 - 안 얹은 배포는 TestComposeRenderMatchesTheFrozenOldLayers 가 옛 판과 같다고 잰다.
// README 두 판이 같은 덮개 줄을 적는지도 본다(선택 파일에 적어야 /fd-update 의 렌더가 같은 마운트를 본다).
func TestComposeTLSFilesOverlay(t *testing.T) {
	const host = "/srv/fdtest/tls"
	files := []string{"compose.yaml", "compose.postgres.yaml"}
	withTLS := append(slices.Clone(files), "compose.tls.yaml")
	env := pgLayerEnv()
	env["FD_TLS_HOST"] = host
	base := mustRender(t, env, nil, files...)
	got := mustRender(t, env, nil, withTLS...)
	for _, name := range got.serviceNames() {
		want := base.Services[name].Volumes
		have := got.Services[name].Volumes
		if name != "flightdeck" {
			if !reflect.DeepEqual(want, have) {
				t.Errorf("덮개가 %s 의 마운트를 바꾼다 - 인증서 자리는 서버에만 붙는다", name)
			}
			continue
		}
		if len(have) != len(want)+1 {
			t.Fatalf("덮개를 얹은 서버의 마운트가 %d 개다 - 원래 %d 개에 /tls 하나만 더해야 한다", len(have), len(want))
		}
		for _, v := range want {
			if s, ro, ok := got.Services[name].mount(v.Target); !ok || s != v.Source || ro != v.ReadOnly {
				t.Errorf("덮개가 서버의 %s 마운트를 바꾼다(%q ro=%v)", v.Target, s, ro)
			}
		}
	}
	var tlsMount bool
	for _, v := range got.Services["flightdeck"].Volumes {
		if v.Target != "/tls" {
			continue
		}
		tlsMount = true
		if v.Type != "bind" || v.Source != host || !v.ReadOnly {
			t.Errorf("/tls 가 %s %q ro=%v 다 - FD_TLS_HOST 를 읽기 전용 bind 로 붙여야 한다", v.Type, v.Source, v.ReadOnly)
		}
		if v.Bind.CreateHostPath == nil || *v.Bind.CreateHostPath {
			t.Errorf("/tls 의 create_host_path 가 %v 다 - false 여야 없는 원천에 빈 폴더가 붙지 않는다", v.Bind.CreateHostPath)
		}
		if v.Source == v.Target {
			t.Errorf("/tls 의 원본과 대상이 같다 - fdrepos · /fd-update 가 저장소 슬롯으로 읽는다")
		}
	}
	if !tlsMount {
		t.Fatal("덮개를 얹은 서버에 /tls 마운트가 없다")
	}
	delete(env, "FD_TLS_HOST")
	if _, stderr, err := renderCompose(t, env, nil, withTLS...); err == nil || !strings.Contains(stderr, "FD_TLS_HOST") {
		t.Errorf("FD_TLS_HOST 없이 덮개가 렌더됐거나(%v) 오류가 그 이름을 안 댄다:\n%s", err, stderr)
	}
	root := pluginRoot(t)
	for _, readme := range []string{"README.ko.md", "README.md"} {
		raw, err := os.ReadFile(filepath.Join(root, readme))
		if err != nil {
			t.Fatal(err)
		}
		for _, ln := range []string{"COMPOSE_FILE=" + strings.Join(withTLS, ":"), "FD_TLS=files", "FD_TLS_HOST=/", "FD_TLS_CERT=/tls/", "FD_TLS_KEY=/tls/"} {
			if !strings.Contains(string(raw), "\n"+ln) {
				t.Errorf("%s 가 선택 파일 줄 %q 를 적지 않는다", readme, ln)
			}
		}
	}
}

func ptr[T any](v T) *T { return &v }

// TestComposeObservedDropsOnlyTheRepoSlots 는 저장소 마운트 떼기 덮개(compose.observed.yaml)가 서버의 저장소 슬롯(FD_REPOS…FD_REPOS4)만
// 떼고 FD_GIT_READER=observed-only 를 싣는다는 것이다: 덮개를 얹은 렌더의 서버 볼륨은 기본 렌더의 볼륨에서 원본 = 대상인 읽기 전용 bind
// (저장소 슬롯 꼴)를 뺀 것과 같고, 다른 서비스 · 다른 칸은 그대로다. 기본 렌더(덮개 없음)는 저장소 슬롯을 지금처럼 붙이고 깃발은 빈 값이다
// - 지금 운영과 갱신 사슬의 마운트 맞대기가 안 바뀐다. compose.yaml 에 서버 볼륨을 더하고 덮개에 안 더하면 여기서 선다(덮개는 목록을
// 통째로 덮는다).
func TestComposeObservedDropsOnlyTheRepoSlots(t *testing.T) {
	env := pgLayerEnv()
	env["FD_REPOS"], env["FD_REPOS2"] = "/srv/fdtest/repos-a", "/srv/fdtest/repos-b"
	base := mustRender(t, env, nil, "compose.yaml", "compose.postgres.yaml")
	over := mustRender(t, env, nil, "compose.yaml", "compose.postgres.yaml", "compose.observed.yaml")
	type vol struct{ src, dst string }
	var want, got []vol
	repos := 0
	for _, v := range base.Services["flightdeck"].Volumes {
		if v.Type == "bind" && v.Source == v.Target && v.ReadOnly {
			repos++
			continue
		}
		want = append(want, vol{v.Source, v.Target})
	}
	for _, v := range over.Services["flightdeck"].Volumes {
		got = append(got, vol{v.Source, v.Target})
	}
	if repos < 2 || !slices.Equal(got, want) {
		t.Fatalf("덮개의 서버 볼륨 %v - 기본 렌더(%v)에서 저장소 슬롯 %d개만 뺀 것이어야 한다", got, want, repos)
	}
	if v, _ := over.Services["flightdeck"].env("FD_GIT_READER"); v != "observed-only" {
		t.Fatalf("덮개의 FD_GIT_READER = %q - observed-only 여야 한다", v)
	}
	if v, _ := base.Services["flightdeck"].env("FD_GIT_READER"); v != "" {
		t.Fatalf("기본 렌더의 FD_GIT_READER = %q - 빈 값(mount)이어야 한다", v)
	}
	fdBase, fdOver := base.Services["flightdeck"], over.Services["flightdeck"]
	fdBase.Volumes, fdOver.Volumes = nil, nil
	delete(fdBase.Environment, "FD_GIT_READER")
	delete(fdOver.Environment, "FD_GIT_READER")
	base.Services["flightdeck"], over.Services["flightdeck"] = fdBase, fdOver
	if !reflect.DeepEqual(base, over) {
		t.Fatalf("덮개가 저장소 슬롯 · 깃발 밖의 칸도 바꿨다:\n%+v\n%+v", base, over)
	}
}
