package main

// 공개 이미지 배포(compose.image.yaml · .github/workflows/image.yml)의 시험. 렌더는 deploypg_test.go 의 renderComposeJSON 이다.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

const (
	imageOverlay  = "compose.image.yaml"
	imageWorkflow = ".github/workflows/image.yml"
	imageReadmeKo = "README 「공개 이미지로 띄우기」"
)

// renderServices 는 compose 렌더의 서비스들을 칸 그대로(맵) 낸다 - composeSvc 가 안 읽는 칸까지 맞대려고.
func renderServices(t *testing.T, env map[string]string, files ...string) map[string]map[string]any {
	t.Helper()
	raw, stderr, err := renderComposeJSON(t, env, nil, files...)
	if err != nil {
		t.Fatalf("compose config(%v) 가 실패했다: %v\n%s", files, err, stderr)
	}
	var m struct {
		Services map[string]map[string]any `json:"services"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("compose config 의 JSON 을 못 읽었다: %v", err)
	}
	return m.Services
}

// TestComposeImageOverlayFollowsTheBase 는 공개 이미지 덮개가 compose.yaml 의 짓는 길만 레지스트리 이미지로 바꾸는지 잰다:
//   - compose.yaml 에서 짓는 서비스 **전부**가 덮개를 얹으면 짓지 않고, 이미지는 FD_IMAGE_REPO/<로컬 이름에서 :local 을 뗀 것>:FD_IMAGE_TAG 다
//     (compose.yaml 에 서비스가 늘면 덮개도 늘어야 한다 - 안 늘면 그 서비스만 소스로 지어 판이 섞인다).
//   - 짓는 길(build) · 이미지 칸 말고는 렌더가 칸 하나까지 같다(마운트 · 환경 · 시크릿 · 의존을 덮개가 바꾸지 않는다).
//   - 올리는 쪽(image.yml)이 같은 이미지 이름을 같은 빌드 자리(compose.yaml 의 build.context)에서 짓는다.
func TestComposeImageOverlayFollowsTheBase(t *testing.T) {
	root := pluginRoot(t)
	env := pgLayerEnv()
	base := renderServices(t, env, "compose.yaml")
	env["FD_IMAGE_REPO"] = "ghcr.io/example"
	env["FD_IMAGE_TAG"] = "1.2.3"
	over := renderServices(t, env, "compose.yaml", imageOverlay)

	contexts := map[string]string{} // 이미지 이름 → compose.yaml 의 빌드 자리(저장소 루트 기준)
	for name, svc := range base {
		b, ok := svc["build"].(map[string]any)
		if !ok {
			continue
		}
		local, _ := svc["image"].(string)
		stem, ok := strings.CutSuffix(local, ":local")
		if !ok || stem == "" {
			t.Fatalf("compose.yaml 의 %s 가 지은 이미지 이름 %q 가 <이름>:local 이 아니다", name, local)
		}
		ctx, _ := b["context"].(string)
		rel, err := filepath.Rel(root, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if df, _ := b["dockerfile"].(string); df != "" && df != "Dockerfile" {
			t.Errorf("compose.yaml 의 %s 가 Dockerfile 아닌 %q 로 짓는다 - image.yml 은 <자리>/Dockerfile 로 짓는다", name, df)
		}
		if prev, ok := contexts[stem]; ok && prev != rel {
			t.Errorf("이미지 %s 를 두 자리(%s · %s)에서 짓는다", stem, prev, rel)
		}
		contexts[stem] = rel
		got := over[name]
		if _, still := got["build"]; still {
			t.Errorf("덮개를 얹어도 %s 가 짓는다 - 그 서비스만 소스 이미지로 떠 판이 섞인다", name)
		}
		if want := "ghcr.io/example/" + stem + ":1.2.3"; got["image"] != want {
			t.Errorf("덮개의 %s 이미지가 %v 다 - %s 여야 한다", name, got["image"], want)
		}
	}
	if len(contexts) != 2 {
		t.Fatalf("compose.yaml 에서 지은 이미지가 %d 벌이다(%v) - flightdeck · flightdeck-pg 둘이어야 한다", len(contexts), contexts)
	}

	strip := func(m map[string]map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for n, svc := range m {
			c := map[string]any{}
			for k, v := range svc {
				if k != "build" && k != "image" {
					c[k] = v
				}
			}
			out[n] = c
		}
		return out
	}
	if b, o := strip(base), strip(over); !reflect.DeepEqual(b, o) {
		for n := range b {
			if !reflect.DeepEqual(b[n], o[n]) {
				t.Errorf("덮개가 %s 의 짓는 길 · 이미지 밖의 칸을 바꿨다:\n%v\n%v", n, b[n], o[n])
			}
		}
		if len(b) != len(o) {
			t.Errorf("덮개가 서비스 수를 바꿨다: %d → %d", len(b), len(o))
		}
	}

	raw, err := os.ReadFile(filepath.Join(root, imageWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	wf := string(raw)
	matrix := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\s*- \{ image: ([a-z0-9-]+), context: ([a-z0-9./-]+) \}\s*$`).FindAllStringSubmatch(wf, -1) {
		matrix[m[1]] = m[2]
	}
	if !reflect.DeepEqual(matrix, contexts) {
		t.Errorf("image.yml 이 짓는 이미지 · 자리 %v 가 compose.yaml 의 %v 와 다르다", matrix, contexts)
	}
	for _, want := range []string{
		"file: ${{ matrix.context }}/Dockerfile",
		"tags: ${{ steps.ref.outputs.ref }}",
		`echo "ref=ghcr.io/$owner/$IMAGE:$version"`,
		"version=$(jq -r .version .claude-plugin/plugin.json)",
	} {
		if !strings.Contains(wf, want) {
			t.Errorf("image.yml 에 %q 가 없다 - 판(plugin.json) 하나의 태그로 compose.yaml 과 같은 자리를 짓지 않는다", want)
		}
	}
}

// TestComposeImageOverlayNeedsRepoAndTag 는 덮개가 이미지 자리 · 판을 기본값 없이 받는지 잰다: 둘 중 하나가 빠지거나 비면 설정 해석에서
// README 절을 대며 선다(떠다니는 태그 · 남의 이름공간으로 떨어지지 않는다).
func TestComposeImageOverlayNeedsRepoAndTag(t *testing.T) {
	cases := map[string]map[string]string{
		"자리 없음":  {"FD_IMAGE_TAG": "1.2.3"},
		"판 없음":   {"FD_IMAGE_REPO": "ghcr.io/example"},
		"판 빈 값":  {"FD_IMAGE_REPO": "ghcr.io/example", "FD_IMAGE_TAG": ""},
		"자리 빈 값": {"FD_IMAGE_REPO": "", "FD_IMAGE_TAG": "1.2.3"},
	}
	names := make([]string, 0, len(cases))
	for n := range cases {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		env := pgLayerEnv()
		for k, v := range cases[n] {
			env[k] = v
		}
		_, stderr, err := renderCompose(t, env, nil, "compose.yaml", imageOverlay)
		if err == nil || !strings.Contains(stderr, imageReadmeKo) {
			t.Errorf("%s: 덮개가 설정 해석에서 안 섰다(%v):\n%s", n, err, stderr)
		}
	}
}

// TestImageDocsNameARealSection 은 덮개의 거절 문구가 가리키는 README 절이 두 README 에 실제 절로 있고, 그 절이 덮개 · 두 변수를
// 말하는지 잰다.
func TestImageDocsNameARealSection(t *testing.T) {
	for readme, head := range map[string]string{
		"README.ko.md": "\n### 공개 이미지로 띄우기\n",
		"README.md":    "\n### Running from published images\n",
	} {
		_, sec, ok := strings.Cut(readmeBody(t, readme), head)
		if !ok {
			t.Errorf("%s 에 %q 절이 없다", readme, strings.TrimSpace(head))
			continue
		}
		sec, _, _ = strings.Cut(sec, "\n## ")
		sec, _, _ = strings.Cut(sec, "\n### ")
		for _, w := range []string{imageOverlay, "FD_IMAGE_REPO", "FD_IMAGE_TAG", "fdc up -d --build"} {
			if !strings.Contains(sec, w) {
				t.Errorf("%s 의 %q 절에 %q 가 없다", readme, strings.TrimSpace(head), w)
			}
		}
		if blocks := readmeBlocks(sec); !slices.ContainsFunc(blocks, func(b string) bool { return strings.Contains(b, "compose.image.yaml") }) {
			t.Errorf("%s 의 %q 절에 덮개를 켜는 bash 블록이 없다", readme, strings.TrimSpace(head))
		}
	}
}

// TestUpdateSkillFollowsTheImageOverlay 는 /fd-update(정본 · 번역본)의 사전 점검과 갱신 사슬을 스킬의 글자 그대로 돌려, 선택 파일의
// COMPOSE_FILE 줄이 공개 이미지 덮개를 켠 서버에서 새 판 자리의 plugin.json 판을 FD_IMAGE_TAG 로 싣는지 잰다: 점검 · 맞대기 렌더 ·
// 맞대기 · 올리기가 그 판으로 돌고, 내리기 전에 새 자리에서 그 판 이미지를 받고(pull), 선택 파일의 FD_IMAGE_TAG 줄만 그 판으로 바뀐다
// (다른 줄 · 줄 차례는 그대로, 사본 파일이 남지 않는다). 받기가 서거나 판을 못 읽으면 내리지 않고 선택 파일도 그대로다. 덮개가 없는
// 소스 빌드 서버에서는 받지 않고 FD_IMAGE_TAG 를 싣지 않으며 선택 파일을 건드리지 않는다.
//
// ★ 이 갈래가 없을 때 덮개를 켠 서버에서 갱신하면 새 판 플러그인 옆에 선택 파일의 옛 판 이미지가 그대로 떴다(점검 · 맞대기도 옛 판
// 바이너리로 돌았다).
func TestUpdateSkillFollowsTheImageOverlay(t *testing.T) {
	t.Parallel()
	const newVer, oldVer = "9.8.7", "1.2.3"
	imgSel := strings.Replace(updatePGSel, "compose.postgres.yaml\n", "compose.postgres.yaml:"+imageOverlay+"\n", 1) +
		"FD_IMAGE_TAG=" + oldVer + "\nFD_IMAGE_REPO=ghcr.io/example\n"
	raised := strings.Replace(imgSel, "FD_IMAGE_TAG="+oldVer+"\n", "", 1) + "FD_IMAGE_TAG=" + newVer + "\n"
	fill := strings.NewReplacer("<마켓플레이스>", "M", "<새 버전>", "V", "<marketplace>", "M", "<new version>", "V")
	for _, f := range []string{"SKILL.ko.md", "SKILL.md"} {
		chain, check := updateChain(t, f), fill.Replace(updateSelfcheck(t, f))
		for _, shell := range skillShells(t) {
			procRun(t, f+"/"+shell.name, func(t *testing.T) {
				r := newProcRig(t, shell, readmeProcs{})
				dst := filepath.Join(r.home, ".claude", "plugins", "cache", "M", "flightdeck", "V")
				manifest := filepath.Join(dst, ".claude-plugin", "plugin.json")
				if err := os.MkdirAll(filepath.Dir(manifest), 0o700); err != nil {
					t.Fatal(err)
				}
				r.write(manifest, "{\n  \"name\": \"flightdeck\",\n  \"version\": \""+newVer+"\",\n  \"author\": {}\n}\n")
				script := r.sub(chain) + "\necho \"BLOCK_RC=$?\""
				checkScript := r.sub(check) + "\necho \"BLOCK_RC=$?\""
				r.env["FDT_FD_DB"] = updatePGDB
				start := func(sel string) {
					r.write(r.on(), sel)
					r.write(filepath.Join(r.state, "running.env"), sel)
					r.serverUp("oldp", r.old)
				}
				etcLeft := func() []string {
					ents, err := os.ReadDir(r.etc)
					if err != nil {
						t.Fatal(err)
					}
					var names []string
					for _, e := range ents {
						names = append(names, e.Name())
					}
					return names
				}

				// 덮개를 켠 서버: 새 판으로 받고 · 맞대고 · 고쳐 적고 · 올린다.
				start(imgSel)
				rc, calls, out := r.exec(r.work, script)
				if rc != "0" {
					t.Fatalf("덮개를 켠 서버에서 갱신 사슬이 %s 로 섰다:\n%s", rc, out)
				}
				pull, render, down := calledAt(calls, "pull"), calledAt(calls, "config --format json"), calledAt(calls, "down")
				if !ran(called(calls, "pull"), dst, r.on()) || pull < 0 || pull > render || render > down {
					t.Errorf("내리기 전에 새 자리에서 새 판 이미지를 받지 않았다(받기 %d · 렌더 %d · 내리기 %d):\n%s", pull, render, down, strings.Join(calls, "\n"))
				}
				for _, args := range []string{"pull", "config --format json", deployDiffArgs, "up -d --build"} {
					if got := r.tagOf(args); got != "TAG="+newVer {
						t.Errorf("%s 호출이 새 판(%s)이 아니라 %q 로 돌았다", args, newVer, got)
					}
				}
				if got := r.read(r.on()); got != strings.TrimSpace(raised) {
					t.Errorf("선택 파일이 FD_IMAGE_TAG 줄만 새 판으로 바뀌지 않았다:\n%s\n--- 바랐던 것 ---\n%s", got, raised)
				}
				if left := etcLeft(); len(left) != 1 {
					t.Errorf("선택 파일 자리에 사본이 남았다: %q", left)
				}
				r.write(r.on(), imgSel)
				if rc, _, out := r.exec(r.work, checkScript); rc != "0" || r.tagOf("selfcheck --migrate-first") != "TAG="+newVer {
					t.Errorf("사전 점검이 새 판 이미지로 안 돌았다(rc=%s): %q\n%s", rc, r.tagOf("selfcheck --migrate-first"), out)
				}

				// 선택 파일이 심볼릭 링크다: 가리키는 파일을 고치고 링크는 그대로 둔다.
				start(imgSel)
				real := filepath.Join(r.home, "compose.env.real")
				r.write(real, imgSel)
				if err := os.Remove(r.on()); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(real, r.on()); err != nil {
					t.Fatal(err)
				}
				if rc, _, out := r.exec(r.work, script); rc != "0" {
					t.Fatalf("링크 선택 파일에서 갱신 사슬이 %s 로 섰다:\n%s", rc, out)
				}
				if fi, err := os.Lstat(r.on()); err != nil || fi.Mode()&os.ModeSymlink == 0 {
					t.Errorf("선택 파일 링크가 일반 파일로 바뀌었다(%v)", err)
				}
				if got := r.read(real); got != strings.TrimSpace(raised) {
					t.Errorf("링크가 가리키는 파일이 FD_IMAGE_TAG 줄만 새 판으로 바뀌지 않았다:\n%s", got)
				}
				if err := os.Remove(r.on()); err != nil {
					t.Fatal(err)
				}

				// 선택 파일을 고쳐 적을 사본을 짓다 읽기 오류가 나면(grep 종료 2) 원본을 그대로 두고 내리기 전에 선다 - 오류 앞까지 나온
				// 반쪽 출력으로 바꿔 넣지 않는다.
				r.tool("grep", "#!/bin/sh\nif [ \"$1\" = -v ] && [ \"$2\" = '^FD_IMAGE_TAG=' ]; then echo COMPOSE_FILE=half; exit 2; fi\n"+
					"PATH=/usr/bin:/bin exec grep \"$@\"\n")
				start(imgSel)
				rc, calls, out = r.exec(r.work, script)
				r.tool("grep", "#!/bin/sh\nPATH=/usr/bin:/bin exec grep \"$@\"\n")
				if rc == "0" || called(calls, "down") != "" || called(calls, "up -d --build") != "" {
					t.Errorf("사본을 못 지었는데 사슬이 내렸다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
				}
				if got := r.read(r.on()); got != strings.TrimSpace(imgSel) {
					t.Errorf("사본을 못 지었는데 선택 파일이 바뀌었다:\n%s", got)
				}
				if left := etcLeft(); len(left) != 1 {
					t.Errorf("사본을 못 지은 뒤 선택 파일 자리에 사본이 남았다: %q", left)
				}

				// 주석이 덮개 이름을 적었을 뿐인 소스 빌드 서버: 덮개로 읽지 않는다(받지 않고, 태그를 싣지 않고, 선택 파일을 안 건드린다).
				commented := strings.Replace(updatePGSel, "compose.postgres.yaml\n", "compose.postgres.yaml # "+imageOverlay+" 는 안 쓴다\n", 1)
				if commented == updatePGSel {
					t.Fatal("주석 갈래의 선택 파일을 못 지었다 - 시험의 전제가 틀렸다")
				}
				start(commented)
				rc, calls, out = r.exec(r.work, script)
				if rc != "0" || called(calls, "pull") != "" || r.tagOf("up -d --build") != "TAG=<unset>" {
					t.Errorf("주석에 덮개 이름이 있는 소스 빌드 서버를 덮개로 읽었다(rc=%s, 올리기 %q):\n%s\n%s", rc, r.tagOf("up -d --build"),
						strings.Join(calls, "\n"), out)
				}
				if got := r.read(r.on()); got != strings.TrimSpace(commented) {
					t.Errorf("주석 갈래의 선택 파일이 바뀌었다:\n%s", got)
				}
				r.write(r.on(), commented)
				if rc, _, out := r.exec(r.work, checkScript); rc != "0" || r.tagOf("selfcheck --migrate-first") != "TAG=<unset>" {
					t.Errorf("주석 갈래의 사전 점검이 FD_IMAGE_TAG 를 실었다(rc=%s): %q\n%s", rc, r.tagOf("selfcheck --migrate-first"), out)
				}

				// 레지스트리에 그 판이 아직 없다: 내리지 않고, 선택 파일도 옛 판 그대로다.
				start(imgSel)
				r.env["FDT_FAIL"] = " pull$"
				rc, calls, out = r.exec(r.work, script)
				delete(r.env, "FDT_FAIL")
				if rc == "0" || called(calls, "down") != "" || called(calls, "up -d --build") != "" || !strings.Contains(out, "FD_IMAGE_TAG="+newVer) {
					t.Errorf("새 판 이미지를 못 받았는데 사슬이 내리기 전에 서지 않았거나 그 판을 대지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
				}
				if got := r.read(r.on()); got != strings.TrimSpace(imgSel) {
					t.Errorf("받기가 섰는데 선택 파일이 바뀌었다:\n%s", got)
				}

				// 새 판 자리에서 판을 못 읽는다: compose 를 부르지 않고 선다(옛 판 이미지로 점검 · 기동하지 않는다).
				r.write(manifest, "{}\n")
				start(imgSel)
				rc, calls, out = r.exec(r.work, script)
				if rc == "0" || len(composeCalls(calls)) != 0 || !strings.Contains(out, "plugin.json") {
					t.Errorf("판을 못 읽었는데 사슬이 compose 를 불렀거나 그 까닭을 대지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
				}
				if rc, calls, out := r.exec(r.work, checkScript); rc == "0" || len(composeCalls(calls)) != 0 {
					t.Errorf("판을 못 읽었는데 사전 점검이 compose 를 불렀다(rc=%s):\n%s", rc, out)
				}
				if got := r.read(r.on()); got != strings.TrimSpace(imgSel) {
					t.Errorf("판을 못 읽었는데 선택 파일이 바뀌었다:\n%s", got)
				}

				// 덮개가 없는 소스 빌드 서버: 받지 않고, FD_IMAGE_TAG 를 싣지 않고, 선택 파일을 건드리지 않는다.
				start(updatePGSel)
				rc, calls, out = r.exec(r.work, script)
				if rc != "0" || called(calls, "pull") != "" || r.tagOf("up -d --build") != "TAG=<unset>" || r.tagOf("config --format json") != "TAG=<unset>" {
					t.Errorf("덮개 없는 서버의 갱신이 달라졌다(rc=%s, 올리기 %q):\n%s\n%s", rc, r.tagOf("up -d --build"), strings.Join(calls, "\n"), out)
				}
				if got := r.read(r.on()); got != strings.TrimSpace(updatePGSel) {
					t.Errorf("덮개 없는 서버의 선택 파일이 바뀌었다:\n%s", got)
				}
				if rc, _, out := r.exec(r.work, checkScript); rc != "0" || r.tagOf("selfcheck --migrate-first") != "TAG=<unset>" {
					t.Errorf("덮개 없는 서버의 사전 점검이 FD_IMAGE_TAG 를 실었다(rc=%s): %q\n%s", rc, r.tagOf("selfcheck --migrate-first"), out)
				}
			})
		}
	}
}

// TestUpdateSkillReadsTheVersionLikeTheReadme 는 /fd-update 가 새 판을 README 「공개 이미지로 띄우기」 덩이와 같은 글자로 plugin.json 에서
// 읽는지 잰다 - 두 길이 같은 판을 FD_IMAGE_TAG 로 적어야 한다(image.yml 도 그 version 하나로 태그를 단다).
func TestUpdateSkillReadsTheVersionLikeTheReadme(t *testing.T) {
	const read = `sed -n 's/^ *"version": *"\([0-9]*\.[0-9]*\.[0-9]*\)".*/\1/p'`
	for _, f := range []string{"README.ko.md", "README.md"} {
		if !strings.Contains(readmeBody(t, f), "v=$("+read+" .claude-plugin/plugin.json)") {
			t.Errorf("%s 의 덮개 덩이가 판을 %s 로 읽지 않는다", f, read)
		}
	}
	for _, f := range []string{"SKILL.ko.md", "SKILL.md"} {
		for name, text := range map[string]string{"갱신 사슬": updateChain(t, f), "사전 점검": updateSelfcheck(t, f)} {
			if n := strings.Count(text, "fdimg=$("+read+" ~/.claude/plugins/cache/"); n != 1 {
				t.Errorf("fd-update/%s 의 %s 에서 새 판 자리의 plugin.json 을 README 와 같은 글자로 읽는 자리가 %d 곳이다 - 한 곳이어야 한다", f, name, n)
			}
		}
	}
}
