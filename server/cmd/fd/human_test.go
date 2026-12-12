package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
)

func TestParseHumanWrappers(t *testing.T) {
	ws, bad := parseHumanWrappers(" a:b , ,c:d,broken,e:/abs/path,f:")
	want := []judge.HumanWrapper{{Entrypoint: "a", Parent: "b"}, {Entrypoint: "c", Parent: "d"}}
	if !reflect.DeepEqual(ws, want) || bad != "broken" {
		t.Fatalf("= %+v %q", ws, bad)
	}
}

// 설정 합치기: 래퍼 짝은 기본 · 파일 · 환경을 모두 더하고(기본은 못 뺀다), 끄는 손잡이는 환경이 파일을 이긴다. 깨진 파일 · 모르는 값은
// 경고와 함께 켠 채로 둔다.
func TestLoadHumanConfig(t *testing.T) {
	dir := t.TempDir()
	envOf := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	base := map[string]string{"FD_STATE_DIR": dir}

	c := loadHumanConfig(envOf(base), "")
	if c.Legacy || !reflect.DeepEqual(c.Wrappers, judge.DefaultHumanWrappers) || c.Warn != "" {
		t.Fatalf("파일 · 환경 없음 = %+v", c)
	}

	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, HumanConfigName), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"human_driven":"legacy","human_wrappers":[{"entrypoint":"x","parent":"y"},{"entrypoint":"","parent":"z"}]}`)
	c = loadHumanConfig(envOf(base), "")
	if !c.Legacy || len(c.Wrappers) != 2 || c.Wrappers[1] != (judge.HumanWrapper{Entrypoint: "x", Parent: "y"}) {
		t.Fatalf("파일 = %+v", c)
	}
	env := map[string]string{"FD_STATE_DIR": dir, EnvHumanDriven: "on-please", EnvHumanWrappers: "p:q"}
	c = loadHumanConfig(envOf(env), "")
	if c.Legacy || !strings.Contains(c.Warn, "on-please") || len(c.Wrappers) != 3 {
		t.Fatalf("환경이 파일을 이김 · 모르는 값 경고 · 짝 더함 = %+v", c)
	}

	write(`{not json`)
	c = loadHumanConfig(envOf(base), "")
	if c.Legacy || c.Warn == "" || !reflect.DeepEqual(c.Wrappers, judge.DefaultHumanWrappers) {
		t.Fatalf("깨진 파일 = %+v", c)
	}
}

// human.json 은 일반 파일 · 크기 상한 안일 때만 읽는다(넘으면 경고와 함께 켠 채). 환경이 끄는 손잡이면 파일을 아예 안 연다 - 깨진 파일의
// 경고도 없다.
func TestHumanFileKindAndSize(t *testing.T) {
	envOf := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	dir := t.TempDir()
	path := filepath.Join(dir, HumanConfigName)
	base := map[string]string{"FD_STATE_DIR": dir}

	// 상한을 넘는 파일: 내용은 끄는 손잡이지만 읽지 않는다. 대조: 상한 딱 맞는 같은 내용은 읽는다.
	body := `{"human_driven":"legacy"}`
	for _, c := range []struct {
		size   int
		legacy bool
	}{{humanFileMax, true}, {humanFileMax + 1, false}} {
		if err := os.WriteFile(path, []byte(body+strings.Repeat(" ", c.size-len(body))), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := loadHumanConfig(envOf(base), "")
		if cfg.Legacy != c.legacy || (cfg.Warn != "") == c.legacy {
			t.Fatalf("%d 바이트 human.json = %+v, 끔 %v 여야 한다", c.size, cfg, c.legacy)
		}
	}

	// 일반 파일이 아님(폴더).
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg := loadHumanConfig(envOf(base), ""); cfg.Legacy || !strings.Contains(cfg.Warn, "일반 파일이 아니다") {
		t.Fatalf("폴더 human.json = %+v", cfg)
	}

	// 환경 끄는 손잡이: 깨진 파일을 안 읽는다(경고 없음).
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadHumanConfig(envOf(map[string]string{"FD_STATE_DIR": dir, EnvHumanDriven: "legacy"}), "")
	if !cfg.Legacy || cfg.Warn != "" || cfg.Source != EnvHumanDriven {
		t.Fatalf("환경 끔 + 깨진 파일 = %+v, 파일을 안 읽고 끔이어야 한다", cfg)
	}
}

// 감사: 하네스의 입력 모드 환경(ATTENDED)을 읽는 운영 코드는 사람 손 판정의 겉(human.go) 하나다 - 다른 자리가 직접 읽으면 판정이 둘로
// 갈린다. 소스에서 따옴표 친 이름을 찾는다(주석 속 이름은 따옴표가 없다).
func TestOnlyHumanGoReadsTheAttendedEnv(t *testing.T) {
	root := filepath.Join("..", "..")
	var hits []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), `"CLAUDE_CODE_SESSION_ATTENDED"`) {
			hits = append(hits, filepath.ToSlash(p))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(hits, []string{"../../cmd/fd/human.go"}) {
		t.Fatalf("ATTENDED 를 읽는 운영 파일 = %q, human.go 하나여야 한다", hits)
	}
}
