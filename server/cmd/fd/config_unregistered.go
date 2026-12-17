package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// 미등록 표지 - 「이 저장소는 그 서버에 등록되지 않았다」를 서버가 말한 사실(세션 열기의 409 project_unregistered)을 이 기기에 적어 둔 것.
//
// ★ 「미등록이면 어느 서버에도 안 보냄」(스펙 4.2.4)을 묶기(repos[])만으로 켜지 않는 까닭: 이 단계의 기기는 대개 묶기가 비어 있고, 서버는
// 자동 등록 깃발(FD_AUTO_REGISTER, 기본 켬)로 마운트 주인 길의 세션 열기를 지금처럼 받는다. 묶기 없음을 곧 미등록으로 보면 그날부터 소유자
// 기기의 모든 세션이 멈춘다. 그래서 「등록되지 않았다」의 정본은 서버다: 서버가 409 project_unregistered 로 답한 (서버 항목, 저장소)에만
// 표지를 남기고, 그 뒤 그 저장소의 훅 · MCP · CLI 는 그 서버로 **아무것도 보내지 않는다**(SelectServer). `fd project register` 가 묶기를
// 적으면서 표지를 지운다(BindRepo). 깃발을 끈 서버에서는 묶지 않은 저장소마다 첫 409 한 번 뒤로 요청이 0 이다.
//
// ★ servers.json 의 칸이 아니라 따로 둔 파일이다(PlaintextConsentPath 와 같은 까닭) - 옛 판 fd 는 servers.json 의 모르는 칸을 버린 채
// 다시 쓴다. 옛 판은 이 파일을 모르므로 지금처럼 보내고 서버의 409 를 받는다(깨지지 않는다).

// UnregisteredPath 는 미등록 표지 파일의 자리다. config.json 옆이다.
func UnregisteredPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "unregistered.json")
}

// UnregisteredSchema 는 미등록 표지 파일의 판이다.
const UnregisteredSchema = 1

// UnregisteredGuidance 는 미등록 저장소의 안내 한 줄이다(SessionStart 배너 · MCP 도구 · CLI 거절이 같은 글을 낸다).
const UnregisteredGuidance = "이 저장소는 fd 에 등록되지 않았다. `fd project register` 로 등록하면 보드에 보인다"

// UnregisteredMark 는 서버 항목 하나가 저장소 하나(git 공통 디렉토리)의 프로젝트 키 하나를 미등록이라 답한 사실이다. Project 는 그때 연
// 프로젝트 키이고 막기의 축이다 - 같은 저장소라도 다른 키(FD_PROJECT)의 세션은 막지 않는다(그 키는 등록돼 있을 수 있다). Project 가
// 빈 옛 꼴 표지는 키를 모르므로 그 저장소 전체를 막는다(앞선 판 그대로) - 등록(BindRepo)이나 같은 짝의 새 표지가 지운다.
type UnregisteredMark struct {
	Server    string    `json:"server"`
	CommonDir string    `json:"common_dir"`
	Project   string    `json:"project,omitempty"`
	At        time.Time `json:"at"`
}

// unregisteredFile 은 unregistered.json 의 꼴이다.
type unregisteredFile struct {
	Schema int                `json:"schema"`
	Marks  []UnregisteredMark `json:"marks"`
}

// ParseUnregisteredFile 은 unregistered.json 을 읽는다. 순수 함수다. 서버 이름이나 공통 디렉토리가 빈 줄은 버린다.
func ParseUnregisteredFile(b []byte) (unregisteredFile, error) {
	var uf unregisteredFile
	if err := json.Unmarshal(b, &uf); err != nil {
		return unregisteredFile{}, err
	}
	if uf.Schema != UnregisteredSchema {
		return unregisteredFile{}, fmt.Errorf("판(schema %d)을 이 fd 가 모른다 - fd 를 갱신해라", uf.Schema)
	}
	out := uf.Marks[:0]
	for _, m := range uf.Marks {
		m.Server, m.CommonDir = strings.TrimSpace(m.Server), strings.TrimSpace(m.CommonDir)
		if m.Server != "" && m.CommonDir != "" {
			m.CommonDir = filepath.Clean(m.CommonDir)
			out = append(out, m)
		}
	}
	uf.Marks = out
	return uf, nil
}

// unregisteredMark 는 묶기가 없는 저장소 commonDir 의 프로젝트 키 project 가 기본 서버(servers[0])에 미등록이라는 표지다. 순수 함수다.
// 묶기가 있으면 표지는 듣지 않는다(묶기가 이긴다 - 사람이 등록했다). 판정은 MarkBlocks 다.
func (c *Config) unregisteredMark(commonDir, project string) (UnregisteredMark, bool) {
	cd := strings.TrimSpace(commonDir)
	if cd == "" || len(c.Servers) == 0 || c.Repo(cd) >= 0 {
		return UnregisteredMark{}, false
	}
	cd = filepath.Clean(cd)
	for _, m := range c.Unregistered {
		if m.Server == c.Servers[0].Name && m.CommonDir == cd && MarkBlocks(m, project) {
			return m, true
		}
	}
	return UnregisteredMark{}, false
}

// MarkBlocks 는 (서버, 저장소)가 맞는 표지 m 이 프로젝트 키 project 의 전송을 막는가다. 순수 함수다. 키가 같을 때만 막는다. 표지에 키가
// 없거나(옛 꼴) 부르는 쪽이 키를 모르면(project 빈 글 - 관측처럼 프로젝트에 매이지 않는 전송) 막는다 - 모르는 것을 「다른 키」로 접어
// 미등록 저장소의 것을 내보내지 않는다.
func MarkBlocks(m UnregisteredMark, project string) bool {
	mk, pk := strings.TrimSpace(m.Project), strings.TrimSpace(project)
	return mk == "" || pk == "" || mk == pk
}

// UnregisteredRefusal 은 표지 m 으로 보내지 않는 사유다.
func UnregisteredRefusal(m UnregisteredMark) string {
	return UnregisteredGuidance + " - 서버 " + clip(m.Server, 64) + " 가 이 저장소(" + clip(m.CommonDir, 200) + ")의 프로젝트 " +
		clip(orDash(m.Project), 64) + " 를 미등록이라 답해 이 저장소에서는 아무것도 보내지 않는다"
}

// WithUnregistered 는 (server, commonDir, project) 표지를 넣은(같은 셋이면 바꾼) 설정이다. 순수 함수다(사본을 낸다). 같은 (server,
// commonDir) 의 옛 꼴 표지(키 없음)는 뺀다 - 그 서버가 방금 키를 대어 답했으니 키 없는 옛 답은 새 답으로 갈음한다.
func WithUnregistered(cfg Config, m UnregisteredMark) Config {
	m.CommonDir = filepath.Clean(strings.TrimSpace(m.CommonDir))
	m.Project = strings.TrimSpace(m.Project)
	m.At = m.At.UTC()
	out := []UnregisteredMark{m}
	for _, o := range cfg.Unregistered {
		samePair := o.Server == m.Server && o.CommonDir == m.CommonDir
		if samePair && (o.Project == m.Project || strings.TrimSpace(o.Project) == "") {
			continue
		}
		out = append(out, o)
	}
	cfg.Unregistered = out
	return cfg
}

// withoutUnregistered 는 commonDir 의 표지를 모두 뺀 설정이다. 순수 함수다(사본을 낸다).
func withoutUnregistered(cfg Config, commonDir string) Config {
	cd := filepath.Clean(strings.TrimSpace(commonDir))
	var out []UnregisteredMark
	for _, m := range cfg.Unregistered {
		if m.CommonDir != cd {
			out = append(out, m)
		}
	}
	cfg.Unregistered = out
	return cfg
}

// liveUnregistered 는 쓸 표지다: 서버 항목이 아직 있고 그 저장소가 묶이지 않은 것만. 순수 함수다. 항목이 지워졌으면 표지도 사라진다 -
// 같은 이름의 항목이 다른 서버로 다시 생기면 그 서버는 아직 답한 적이 없다.
func liveUnregistered(cfg Config) []UnregisteredMark {
	var out []UnregisteredMark
	for _, m := range cfg.Unregistered {
		if cfg.Server(m.Server) >= 0 && cfg.Repo(m.CommonDir) < 0 {
			out = append(out, m)
		}
	}
	return out
}

// encodeUnregistered 는 표지 파일 쓰기다. 살아 있는 표지가 없으면 파일을 지운다.
func encodeUnregistered(path string, cfg Config) (fileWrite, error) {
	w := fileWrite{Path: UnregisteredPath(path)}
	live := liveUnregistered(cfg)
	if len(live) == 0 {
		return w, nil
	}
	buf, err := json.MarshalIndent(unregisteredFile{Schema: UnregisteredSchema, Marks: live}, "", "  ")
	if err != nil {
		return fileWrite{}, fmt.Errorf("미등록 표지 직렬화 실패: %w", err)
	}
	w.Data = append(buf, '\n')
	return w, nil
}
