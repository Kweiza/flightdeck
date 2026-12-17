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
