package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// db-backup 의 /data(덤프 뒤 첨부 사본이 서버와 같은 ~/.flightdeck 를 읽기 전용으로 붙인 자리)는 이 판에서 처음 붙는다. 그 마운트가 없는
// 옛 판에서 오는 갱신이 deploy-diff 에서 서지 않고(deployMountIntroduced), 모양이 다르면 그대로 서는지 잰다.

// deployMountCase 는 deployRunning · deployRender(nil) 에 db-backup 의 /data 를 얹어 fd deploy-diff 를 돌린다. running · render 가 nil 이면
// 그쪽에 그 마운트가 없다.
func deployMountCase(t *testing.T, running map[string]any, render map[string]any) (int, string) {
	t.Helper()
	var inspect []map[string]any
	var next map[string]any
	if err := json.Unmarshal([]byte(deployRunning), &inspect); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(deployRender(nil)), &next); err != nil {
		t.Fatal(err)
	}
	if running != nil {
		bak := inspect[2]
		bak["Mounts"] = append(bak["Mounts"].([]any), running)
	}
	if render != nil {
		bak := next["services"].(map[string]any)["db-backup"].(map[string]any)
		bak["volumes"] = append(bak["volumes"].([]any), render)
	}
	a, _ := json.Marshal(inspect)
	b, _ := json.Marshal(next)
	var out bytes.Buffer
	rc := runDeployDiff(nil, strings.NewReader(string(a)+"\n"+string(b)+"\n"), &out)
	return rc, out.String()
}

func TestDeployDiffAdmitsTheFirstBackupDataMount(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	serverData := "/home/u/.flightdeck" // deployRunning · deployRendered 의 서버 /data 원천
	ro := func(typ, src string, readOnly bool) map[string]any {
		m := map[string]any{"type": typ, "source": src, "target": "/data"}
		if readOnly {
			m["read_only"] = true
		}
		return m
	}
	for _, tc := range []struct {
		name    string
		running map[string]any
		render  map[string]any
		rc      int
	}{
		{"옛 판에 없고 서버와 같은 원천 · 읽기 전용", nil, ro("bind", serverData, true), 0},
		{"둘 다 같은 원천", map[string]any{"Type": "bind", "Source": serverData, "Destination": "/data"}, ro("bind", serverData, true), 0},
		{"옛 판에 없고 쓰기 가능", nil, ro("bind", serverData, false), 1},
		{"옛 판에 없고 다른 원천", nil, ro("bind", "/srv/other-data", true), 1},
		{"옛 판에 없고 볼륨", nil, ro("volume", "flightdeck-pgdata", true), 1},
		{"도는 쪽이 다른 원천", map[string]any{"Type": "bind", "Source": "/srv/other-data", "Destination": "/data"}, ro("bind", serverData, true), 1},
		{"도는 쪽에만 있다", map[string]any{"Type": "bind", "Source": serverData, "Destination": "/data"}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, out := deployMountCase(t, tc.running, tc.render)
			if rc != tc.rc || (tc.rc == 1) != strings.Contains(out, "db-backup: 마운트 /data") {
				t.Fatalf("rc=%d(기대 %d):\n%s", rc, tc.rc, out)
			}
			if strings.Contains(out, "other-data") {
				t.Fatalf("칸 이름 말고 값을 냈다:\n%s", out)
			}
		})
	}
}

// bundleBaseCommit 은 db-backup 에 /data 가 붙기 전의 마지막 판(main)이다 - 그 판으로 도는 운영이 이 판으로 올라온다.
const bundleBaseCommit = "4b5fc99f0819e066e0c096a098ef5598575fce19"

// inspectFromRender 는 compose 렌더 JSON 을 그 배치가 떴을 때의 `docker inspect` 배열 꼴로 옮긴다(늘 도는 서비스 셋만): 환경은
// `키=값` 줄, 게시 포트는 HostConfig.PortBindings, 마운트는 bind 원천 · 볼륨 이름(최상위 volumes 의 name), 파일 시크릿은
// /run/secrets/<대상> 의 bind(compose 가 스웜 밖에서 붙이는 꼴), 기동 명령은 이미지 진입점 뒤의 인자(Cmd - 없으면 이미지 CMD serve).
func inspectFromRender(t *testing.T, raw []byte) []byte {
	t.Helper()
	var d renderedDeploy
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, svc := range deployServices {
		r, ok := d.Services[svc]
		if !ok {
			t.Fatalf("옛 판 렌더에 %s 가 없다", svc)
		}
		var env []string
		for k, v := range r.Environment {
			if v != nil {
				env = append(env, k+"="+*v)
			}
		}
		ports := map[string][]map[string]string{}
		for _, p := range r.Ports {
			proto := p.Protocol
			if proto == "" {
				proto = "tcp"
			}
			key := strings.Trim(string(p.Target), `"`) + "/" + proto
			ports[key] = append(ports[key], map[string]string{"HostIp": p.HostIP, "HostPort": p.Published})
		}
		var mounts []map[string]string
		for _, v := range r.Volumes {
			switch {
			case v.Type == "volume" && v.Source == "":
			case v.Type == "volume":
				name := v.Source
				if top, ok := d.Volumes[v.Source]; ok && top.Name != "" {
					name = top.Name
				}
				mounts = append(mounts, map[string]string{"Type": "volume", "Name": name, "Destination": v.Target})
			default:
				mounts = append(mounts, map[string]string{"Type": v.Type, "Source": v.Source, "Destination": v.Target})
			}
		}
		for _, sec := range r.Secrets {
			target := sec.Target
			if target == "" {
				target = sec.Source
			}
			if !strings.HasPrefix(target, "/") {
				target = "/run/secrets/" + target
			}
			mounts = append(mounts, map[string]string{"Type": "bind", "Source": d.Secrets[sec.Source].File, "Destination": target})
		}
		cmd := r.Command
		if cmd == nil && r.Entrypoint == nil {
			cmd = []string{"serve"}
		}
		out = append(out, map[string]any{
			"Config":     map[string]any{"Env": env, "Cmd": cmd, "Labels": map[string]string{"com.docker.compose.service": svc}},
			"HostConfig": map[string]any{"PortBindings": ports},
			"Mounts":     mounts,
		})
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestDeployDiffPassesTheOldMainOntoTheNewRender 는 db-backup 에 /data 가 없던 옛 판(bundleBaseCommit 의 compose.yaml)으로 도는 배치의
// inspect 꼴과, 같은 입력으로 뜬 이 판 compose.yaml 의 실제 렌더를 진짜 deployDiff 에 넣으면 같다(다른 칸 0)는 회귀 시험이다. 손으로 쓴
// 고정본이 아니라 두 판의 compose 렌더를 맞대므로, 이 판에서 처음 붙는 칸이 맞대기 규칙(deployEnvIntroduced · deployMountIntroduced)
// 밖이면 여기서 빨갛다 - /fd-update 의 내리기 전 맞대기에서 선다는 뜻이다. 그리고 그 규칙이 실제로 쓰였는지(옛 판에는 db-backup 의
// /data 가 없다)도 잰다.
func TestDeployDiffPassesTheOldMainOntoTheNewRender(t *testing.T) {
	root := pluginRoot(t)
	dir := t.TempDir()
	body, err := exec.Command("git", "-C", root, "show", bundleBaseCommit+":compose.yaml").Output()
	if err != nil {
		t.Fatalf("옛 판의 compose.yaml 을 꺼내지 못했다: %v", err)
	}
	oldFile := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(oldFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	oldRaw, stderr, err := renderComposeJSON(t, pgLayerEnv(), nil, oldFile)
	if err != nil {
		t.Fatalf("옛 판 렌더가 실패했다: %v\n%s", err, stderr)
	}
	newRaw, stderr, err := renderComposeJSON(t, pgLayerEnv(), nil, "compose.yaml")
	if err != nil {
		t.Fatalf("이 판 렌더가 실패했다: %v\n%s", err, stderr)
	}
	var oldDeploy, newDeploy renderedDeploy
	if err := json.Unmarshal(oldRaw, &oldDeploy); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(newRaw, &newDeploy); err != nil {
		t.Fatal(err)
	}
	if _, ok := renderedShape(oldDeploy, "db-backup").mounts["/data"]; ok {
		t.Fatal("옛 판의 db-backup 에 이미 /data 가 있다 - 이 시험이 처음 붙는 마운트를 안 잰다")
	}
	if _, ok := renderedShape(newDeploy, "db-backup").mounts["/data"]; !ok {
		t.Fatal("이 판의 db-backup 에 /data 가 없다 - 이 시험이 처음 붙는 마운트를 안 잰다")
	}
	var running []inspectedContainer
	if err := json.Unmarshal(inspectFromRender(t, oldRaw), &running); err != nil {
		t.Fatal(err)
	}
	if diffs := deployDiff(running, newDeploy); len(diffs) != 0 {
		t.Fatalf("옛 판으로 도는 배치를 이 판 렌더와 맞대니 다르다 - /fd-update 의 내리기 전 맞대기에서 선다: %q", diffs)
	}
	// 같은 옛 배치에 이 판 렌더의 db-backup /data 를 쓰기 가능으로 바꾸면 선다(규칙이 모양을 본다).
	for i, v := range newDeploy.Services["db-backup"].Volumes {
		if v.Target == "/data" {
			newDeploy.Services["db-backup"].Volumes[i].ReadOnly = false
		}
	}
	if diffs := deployDiff(running, newDeploy); len(diffs) != 1 || diffs[0] != "db-backup: 마운트 /data" {
		t.Fatalf("쓰기 가능한 /data 가 %q 다 - db-backup: 마운트 /data 하나여야 한다", diffs)
	}
}
