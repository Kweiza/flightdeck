package mcpsrv

import (
	"sort"
	"strings"
	"testing"
)

// 도구 스키마 감사 - MCP 도구 스키마에 관측 · 행위자 칸이 0이다(DESIGN 「원칙 ①」: 파생 가능한 사실에는 세션 · 모델이 채우는
// 파라미터를 만들지 않는다). 행위자(누가 · 어느 기기)는 기기 토큰에서, 세션 정체(cc · 워크트리)는 fd 바이너리가 환경에서,
// 관측(branch · head …)은 서버가 git 에서 채운다. 모든 도구의 입력 스키마를 칸 깊이까지 훑는다.

var forbiddenToolArgs = map[string]string{
	"actor": "행위자", "author": "행위자", "by": "행위자", "who": "행위자", "user": "행위자", "owner": "행위자",
	"account": "행위자", "account_id": "행위자", "created_by": "행위자", "via": "행위자",
	"machine": "기기", "machine_id": "기기", "hostname": "기기", "host": "기기",
	"session_id": "세션 정체", "cc_session_id": "세션 정체", "worktree": "세션 정체", "cwd": "세션 정체",
	"branch": "관측", "head": "관측", "head_sha": "관측", "updated": "관측", "ahead": "관측", "behind": "관측", "dirty": "관측",
}

func TestToolSchemasCarryNoActorOrObservationArgs(t *testing.T) {
	ts := Tools()
	props := 0
	var bad []string
	var walk func(tool, at string, schema map[string]any)
	walk = func(tool, at string, schema map[string]any) {
		if p, ok := schema["properties"].(map[string]any); ok {
			for name, sub := range p {
				props++
				if why, ok := forbiddenToolArgs[name]; ok {
					bad = append(bad, tool+": "+at+name+" ("+why+")")
				}
				if m, ok := sub.(map[string]any); ok {
					walk(tool, at+name+".", m)
				}
			}
		}
		if items, ok := schema["items"].(map[string]any); ok {
			walk(tool, at+"[].", items)
		}
	}
	for _, tool := range ts {
		walk(tool.Name, "", tool.InputSchema)
	}
	sort.Strings(bad)
	t.Logf("도구 %d개 · 스키마 칸 %d개를 훑었다. 관측 · 행위자 칸 %d", len(ts), props, len(bad))
	if len(ts) != 10 || props < 30 {
		t.Fatalf("도구 %d개 · 칸 %d개 - 훑기가 무너졌다", len(ts), props)
	}
	if len(bad) > 0 {
		t.Errorf("도구 스키마에 관측 · 행위자 칸이 있다:\n  %s", strings.Join(bad, "\n  "))
	}
}
