package web

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/kweiza/flightdeck/internal/authzaudit"
)

// webLedgerWritingGets 는 화면 라우터(New)에서 원장에 쓰는 GET 이다: 경로 → 왜 괜찮은가. **손으로 고르지 않는다** - 아래 감사가
// New() 의 GET 처리기에서 store 쓰기까지 가는 길(web · service 의 호출 그래프, authzaudit)을 찾아 이 표와 맞댄다. api 의 같은 감사
// (TestLedgerWritingGetsAreFoundFromSource)와 한 함수(authzaudit.Graph.GetsReachingWrite)다.
var webLedgerWritingGets = map[string]string{
	"GET /dashboard": "보드 파생이 관측(ref_state · 변경집합)을 기억한다(rememberRef · rememberChangeSet) - 세션 상태는 안 바꾼다" +
		"(워크트리가 서버에서 사라진 카드는 표시만 한다, service/gone_worktree.go)",
}

// TestWebLedgerWritingGetsAreFoundFromSource 는 고침 2 의 항목 8 의 웹 쪽이다: 화면 라우터의 GET 도 원장 쓰기 감사에 든다. 새로
// 원장에 쓰는 화면 GET 이 생기거나(빨강) 표의 GET 이 더는 안 쓰면(빨강) 표를 고친다.
func TestWebLedgerWritingGetsAreFoundFromSource(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("이 시험 파일의 경로를 못 얻었다")
	}
	dir := filepath.Dir(file)
	root := authzaudit.Root(filepath.Join(dir, "web.go"))
	st, err := authzaudit.LoadStore(root)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := authzaudit.Load(st, authzaudit.Options{Dir: filepath.Join(root, "internal", "service"), Recv: "Service", StoreVia: []string{"s.st"}})
	if err != nil {
		t.Fatal(err)
	}
	g, err := authzaudit.Load(st, authzaudit.Options{Dir: dir, Recv: "handler", StoreVia: []string{"st", "h.svc.Store()"},
		Via: map[string]*authzaudit.Graph{"h.svc": svc}})
	if err != nil {
		t.Fatal(err)
	}
	// 훑기가 닿는지 먼저 잰다 - 화면의 쓰기 표면(drop)이 원장 쓰기로 잡히지 않으면 이 감사는 아무것도 안 잰다.
	if g.ReachesWrite("s.drop") == nil {
		t.Fatal("훑기가 무너졌다 - 화면의 drop 이 원장 쓰기에 안 닿는다고 나온다")
	}
	gets, found, err := g.GetsReachingWrite("New")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("화면 GET 경로 %d개 중 원장에 쓰는 것 %d개", gets, len(found))
	if gets < 1 {
		t.Fatalf("화면 GET 경로가 %d개다 - 훑기가 무너졌다", gets)
	}
	for pat, path := range found {
		t.Logf("  %s: %s", pat, path)
		if _, ok := webLedgerWritingGets[pat]; !ok {
			t.Errorf("화면 %s 가 원장에 쓴다(%s) - 사유와 함께 webLedgerWritingGets 에 올리거나 쓰지 않게 고쳐라", pat, path)
		}
	}
	for pat := range webLedgerWritingGets {
		if _, ok := found[pat]; !ok {
			t.Errorf("webLedgerWritingGets 의 %s 가 원장에 안 쓴다 - 표에서 지워라", pat)
		}
	}
}
