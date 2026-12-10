package observe

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

func TestJudgeSendTable(t *testing.T) {
	base := Stamp{Wall: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Mono: 10 * time.Second}
	at := func(wall, mono time.Duration) Stamp { return Stamp{Wall: base.Wall.Add(wall), Mono: base.Mono + mono} }
	ms := time.Millisecond
	for _, c := range []struct {
		name       string
		now        Stamp
		ok         bool
		age        int64
		why        string
		fixedSkewS int // 두 시점 모두 같은 만큼 틀린 벽 시계
	}{
		{name: "412ms", now: at(412*ms, 412*ms), ok: true, age: 412},
		{name: "5000ms", now: at(5000*ms, 5000*ms), ok: true, age: 5000},
		{name: "5001ms", now: at(5001*ms, 5001*ms), why: DiscardTooOld},
		{name: "벽 뒤로", now: at(-2*time.Second, 100*ms), why: DiscardClockBack},
		{name: "뜀만(벽 3초 · 단조 0.1초)", now: at(3*time.Second, 100*ms), why: DiscardClockJump},
		{name: "잠자기(벽 +1h · 단조 0)", now: at(time.Hour, 0), why: DiscardTooOld},
		{name: "잠자기(둘 다 +1h)", now: at(time.Hour, time.Hour), why: DiscardTooOld},
		{name: "±10분 고정 틀림", now: at(300*ms, 300*ms), ok: true, age: 300, fixedSkewS: 600},
		{name: "-10분 고정 틀림", now: at(300*ms, 300*ms), ok: true, age: 300, fixedSkewS: -600},
	} {
		from, to := base, c.now
		skew := time.Duration(c.fixedSkewS) * time.Second
		from.Wall, to.Wall = from.Wall.Add(skew), to.Wall.Add(skew)
		age, ok, why := JudgeSend(from, to)
		if ok != c.ok || age != c.age || why != c.why {
			t.Errorf("%s: (%d %v %q), 바람 (%d %v %q)", c.name, age, ok, why, c.age, c.ok, c.why)
		}
	}
}

func TestNextSeqTable(t *testing.T) {
	for _, c := range []struct {
		last  int64
		ok    bool
		now   int64
		want  int64
		label string
	}{
		{0, false, 1000, 1000, "없음 · 깨짐"},
		{500, true, 1000, 1000, "지금이 더 크다"},
		{5000, true, 1000, 5001, "시계 뒤로"},
		{1<<62 + 7, true, 1000, 1<<62 + 8, "큰 last"},
		{0, false, 0, 1, "지금 0"},
	} {
		if got := nextSeq(c.last, c.ok, c.now); got != c.want {
			t.Errorf("%s: %d, 바람 %d", c.label, got, c.want)
		}
	}
	dir := t.TempDir()
	for _, raw := range []string{"", "abc", "-3", "12 34"} {
		p := filepath.Join(dir, "s.seq")
		os.WriteFile(p, []byte(raw), 0o600)
		if _, ok := readSeq(p); ok {
			t.Errorf("깨진 seq %q 를 읽었다", raw)
		}
	}
}

func TestJudgeTargetTable(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	origin := "https://a.test"
	hint := func(real, project string, age time.Duration, exists bool) Hint {
		return Hint{Schema: 1, Dest: origin, CommonDir: real, DirID: "1:1", Real: real, DirExists: exists, Project: project, DefaultBranch: "main",
			At: now.Add(-age)}
	}
	base := func() TargetInput {
		return TargetInput{CommonDir: "/r/a/.git", DirID: "1:1", Server: &ServerEntry{Name: "a", Dest: origin}, Token: "fdd_x",
			Hints: []Hint{hint("/r/a/.git", "p", time.Hour, true)}, Now: now}
	}
	cases := []struct {
		name string
		mut  func(*TargetInput)
		want Skip
	}{
		{"통과", func(*TargetInput) {}, ""},
		{"끄기", func(in *TargetInput) { in.Off = true }, SkipOff},
		{"환경 덮어쓰기", func(in *TargetInput) { in.EnvOverride = true }, SkipEnvOverride},
		{"서버 없음", func(in *TargetInput) { in.Server = nil }, SkipNoServer},
		{"묶기 깨짐", func(in *TargetInput) { in.Binding = &Binding{Server: "gone"} }, SkipBindingBroken},
		{"토큰 없음", func(in *TargetInput) { in.Token = "" }, SkipNoDeviceToken},
		{"단서 없음", func(in *TargetInput) { in.Hints = nil }, SkipNoSessionHint},
		{"단서 origin 다름", func(in *TargetInput) { in.Hints[0].Dest = "https://b.test" }, SkipNoSessionHint},
		{"묶기 project 다름", func(in *TargetInput) { in.Binding = &Binding{Server: "a", Project: "q"} }, SkipBindingProject},
		{"같은 project 두 클론", func(in *TargetInput) { in.Hints = append(in.Hints, hint("/r/b/.git", "p", time.Hour, true)) }, SkipClaimedTwice},
		{"7일 지난 단서는 안 셈", func(in *TargetInput) { in.Hints = append(in.Hints, hint("/r/b/.git", "p", 8*24*time.Hour, true)) }, ""},
		{"디렉토리 없는 단서는 안 셈", func(in *TargetInput) { in.Hints = append(in.Hints, hint("/r/b/.git", "p", time.Hour, false)) }, ""},
		{"다른 project 는 안 셈", func(in *TargetInput) { in.Hints = append(in.Hints, hint("/r/b/.git", "q", time.Hour, true)) }, ""},
		{"같은 실경로 둘은 하나", func(in *TargetInput) { in.Hints = append(in.Hints, hint("/r/a/.git", "p", time.Minute, true)) }, ""},
		{"자기 단서도 7일", func(in *TargetInput) { in.Hints[0].At = now.Add(-8 * 24 * time.Hour) }, SkipNoSessionHint},
		{"디렉토리 정체가 바뀜(재클론)", func(in *TargetInput) { in.DirID = "9:9" }, SkipRepoChanged},
		{"같은 호스트 다른 기준 경로", func(in *TargetInput) { in.Server.Dest = origin + "/team-b" }, SkipNoSessionHint},
	}
	for _, c := range cases {
		in := base()
		c.mut(&in)
		tg, skip, _ := JudgeTarget(in)
		if skip != c.want {
			t.Errorf("%s: %q, 바람 %q", c.name, skip, c.want)
		}
		if skip == "" && (tg.Project != "p" || tg.DefaultBranch != "main" || tg.CredFP != CredFP("fdd_x") || tg.CredFP == "fdd_x") {
			t.Errorf("%s: 대상 %+v", c.name, tg)
		}
	}
}

// 심볼릭 링크 별칭으로 적은 단서는 읽을 때 실경로로 풀려 하나로 센다. 다른 클론은 둘이다.
func TestHintAliasesCountOnce(t *testing.T) {
	root, repos := t.TempDir(), t.TempDir()
	repos, _ = filepath.EvalSymlinks(repos)
	a, b := filepath.Join(repos, "a", ".git"), filepath.Join(repos, "b", ".git")
	os.MkdirAll(a, 0o700)
	os.MkdirAll(b, 0o700)
	alias := filepath.Join(repos, "alias")
	if err := os.Symlink(filepath.Join(repos, "a"), alias); err != nil {
		t.Skip("심볼릭 링크 불가")
	}
	origin, now := "https://a.test", time.Now()
	for _, cd := range []string{a, filepath.Join(alias, ".git")} {
		if err := WriteHint(root, Hint{Dest: origin, CommonDir: cd, Project: "p", DefaultBranch: "main", At: now}); err != nil {
			t.Fatal(err)
		}
	}
	// 별칭이 다른 단서 파일이 되지 않게 적을 때도 실경로로 푼다. 손으로 별칭 그대로 적은 단서도 읽을 때 하나로 센다.
	raw := fmt.Sprintf(`{"schema":1,"dest":%q,"common_dir":%q,"project":"p","default_branch":"main","at":%q}`, origin,
		filepath.Join(alias, ".git"), now.Format(time.RFC3339Nano))
	os.WriteFile(filepath.Join(root, DestKey(origin), hintPrefix+"handmade.json"), []byte(raw), 0o600)
	if c := Claimants(LoadHints(root, origin), origin, "p", now); len(c) != 1 {
		t.Fatalf("별칭 셈 %v", c)
	}
	WriteHint(root, Hint{Dest: origin, CommonDir: b, Project: "p", DefaultBranch: "main", At: now})
	if c := Claimants(LoadHints(root, origin), origin, "p", now); len(c) != 2 {
		t.Fatalf("다른 클론 셈 %v", c)
	}
}

func TestAllowWantRefusesBeforeReading(t *testing.T) {
	anc := []model.ObsWantAncestry{{SHA: sha(1), TipSHA: sha(2)}, {SHA: "abc", TipSHA: sha(2)}}
	files := []model.ObsWantFile{{Commit: sha(1), Path: "../.ssh/id_rsa"}, {Commit: sha(1), Path: "README.md"}, {Commit: "abc1234", Path: model.ObsWorkspaceDoc}}
	for i := range 9 {
		files = append(files, model.ObsWantFile{Commit: sha(10 + i), Path: model.ObsWorkspaceDoc})
	}
	a, f, refused := AllowWant(anc, files)
	if len(a) != 1 || len(f) != 8 || refused != 1+3+1 || f[7].Commit != sha(17) {
		t.Fatalf("허용 %d %d 버림 %d", len(a), len(f), refused)
	}
}

func TestClassifyTable(t *testing.T) {
	for _, c := range []struct {
		name string
		r    Reply
		kind string
		code string
	}{
		{"400 꼴", errReply(400, "obs_bad_field", true), OutBug, "obs_bad_field"},
		{"413", errReply(413, "body_too_large", true), OutBug, "body_too_large"},
		{"옛 서버 400 키 요구", errReply(400, "idempotency_key_required", false), OutOldServer, "idempotency_key_required"},
		{"머리 있는 404", errReply(404, "not_found", true), OutNoProject, "not_found"},
		{"머리 없는 404", errReply(404, "not_found", false), OutUnknownPlace, "not_found"},
		{"프록시 405", Reply{Status: 405, Header: http.Header{}, Body: []byte("<html>")}, OutUnknownPlace, ""},
		{"401", errReply(401, "unauthorized", true), OutCredRefused, "unauthorized"},
		{"403", errReply(403, "observation_forbidden", true), OutCredRefused, "observation_forbidden"},
		{"409", errReply(409, "obs_seq_reused", true), OutSeqReused, "obs_seq_reused"},
		{"429", errReply(429, "obs_rate_limited", true, "Retry-After", "7"), OutBackoff, "obs_rate_limited"},
		{"503", errReply(503, "obs_schema_mismatch", true, "Retry-After", "2"), OutBackoff, "obs_schema_mismatch"},
		{"500", errReply(500, "obs_deadlock", true), OutServerError, "obs_deadlock"},
		{"502 되비침", errReply(502, "fdd_SECRET", false), OutServerError, ""},
		{"미도달", Reply{Err: fmt.Errorf("x"), Unreached: true}, OutUnreachable, ""},
		{"결과 모름", Reply{Err: fmt.Errorf("x")}, OutResultLost, ""},
		{"200 깨진 본문", Reply{Status: 200, Body: []byte("{")}, OutResultLost, ""},
		{"409 경로 충돌", errReply(409, "obs_path_collision", true), OutPathCollision, "obs_path_collision"},
	} {
		o := Classify(c.r)
		if o.Kind != c.kind || o.Code != c.code {
			t.Errorf("%s: %s %q, 바람 %s %q", c.name, o.Kind, o.Code, c.kind, c.code)
		}
	}
	// 결과 모름의 갈래: 상한 넘침과 깨진 JSON 을 가른다(넘친 본문이 우연히 풀려도 넘침이다).
	ok := okReply(model.ObservationResult{Accepted: true})
	for name, c := range map[string]struct {
		r   Reply
		why string
	}{
		"넘침":    {Reply{Status: 200, Body: ok.Body, TooLarge: true}, WhyReplyTooLarge},
		"깨진 본문": {Reply{Status: 200, Body: []byte("{")}, WhyReplyBadJSON},
		"끊김":    {Reply{Err: fmt.Errorf("x")}, WhyReplyLost},
	} {
		if o := Classify(c.r); o.Kind != OutResultLost || o.Why != c.why {
			t.Errorf("%s: %s %q", name, o.Kind, o.Why)
		}
	}
	// Retry-After 가 아주 크면 곱하기 전에 상한 - 넘쳐 음수(물러섬 없음)가 되지 않는다.
	for _, v := range []string{"99999999999", "9223372036854775807"} {
		if o := Classify(errReply(429, "x", true, "Retry-After", v)); o.RetryAfter != retryMax {
			t.Errorf("Retry-After %s → %v", v, o.RetryAfter)
		}
	}
	if o := Classify(errReply(429, "x", true, "Retry-After", "9999")); o.RetryAfter != retryMax {
		t.Errorf("Retry-After 상한 %v", o.RetryAfter)
	}
	if o := Classify(errReply(503, "x", true, "Retry-After", "bad")); o.RetryAfter != retryDefault {
		t.Errorf("Retry-After 깨짐 %v", o.RetryAfter)
	}
}

// 응답 반영: want_unknown 은 어느 적재 결과와도 조합되고, 그때는 tree_paths · want 를 그대로 둔다. 자격 물러섬은 같은 자격에서 두 배씩,
// 토큰이 바뀌면 처음부터.
func TestApplyKeepsWantOnWantUnknownAndBacksOffCreds(t *testing.T) {
	tg, now := testTarget(), time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	prev := []string{"web"}
	rs := RepoState{TreePaths: &prev, Want: &StoredWant{Dest: tg.Dest, Project: tg.Project, CredFP: tg.CredFP, At: now}}
	for _, res := range []model.ObservationResult{{StaleSeq: true, WantUnknown: true}, {Accepted: true, Unchanged: true, WantUnknown: true}} {
		_, got := Apply(ServerState{}, rs, Classify(okReply(res)), tg, now)
		if got.TreePaths == nil || fmt.Sprint(*got.TreePaths) != "[web]" || got.Want != rs.Want {
			t.Errorf("%+v: tree_paths %v want %v", res, got.TreePaths, got.Want)
		}
	}
	_, got := Apply(ServerState{}, rs, Classify(okReply(model.ObservationResult{Accepted: true, Want: &model.ObsWantOut{}})), tg, now)
	if got.TreePaths == nil || len(*got.TreePaths) != 0 {
		t.Errorf("칸 없는 tree_paths 는 [] 여야 한다 %v", got.TreePaths)
	}
	sv := ServerState{}
	for i, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		sv, _ = Apply(sv, rs, Classify(errReply(401, "unauthorized", true)), tg, now)
		if sv.Cred.Step != want {
			t.Errorf("#%d 자격 물러섬 %v", i, sv.Cred.Step)
		}
	}
	other := tg
	other.CredFP = CredFP("new")
	sv, _ = Apply(sv, rs, Classify(errReply(403, "observation_forbidden", true)), other, now)
	if sv.Cred.Step != time.Minute {
		t.Errorf("새 토큰 물러섬 %v", sv.Cred.Step)
	}
	for range 10 {
		sv, _ = Apply(sv, rs, Classify(errReply(403, "x", true)), other, now)
	}
	if sv.Cred.Step != credMax {
		t.Errorf("상한 %v", sv.Cred.Step)
	}
}

// 되읽은 물음은 받은 (origin, project, 자격) 이 지금 대상과 같고 10분 안일 때만 쓴다 - 상태 파일의 정체 대조와 따로 잰다.
func TestPlanFromDropsWantOfAnotherTargetOrAge(t *testing.T) {
	tg, now := testTarget(), time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	files := []model.ObsWantFile{{Commit: sha(1), Path: model.ObsWorkspaceDoc}}
	ok := StoredWant{Dest: tg.Dest, Project: tg.Project, CredFP: tg.CredFP, At: now.Add(-time.Minute), Files: files}
	if p := PlanFrom(RepoState{Want: &ok}, tg, now); len(p.Files) != 1 {
		t.Fatalf("맞는 물음 %+v", p)
	}
	for name, mut := range map[string]func(*StoredWant){
		"자격":      func(w *StoredWant) { w.CredFP = "x" },
		"origin":  func(w *StoredWant) { w.Dest = "https://b.test" },
		"project": func(w *StoredWant) { w.Project = "q" },
		"10분 넘음":  func(w *StoredWant) { w.At = now.Add(-11 * time.Minute) },
		"미래":      func(w *StoredWant) { w.At = now.Add(time.Minute) },
	} {
		w := ok
		mut(&w)
		if p := PlanFrom(RepoState{Want: &w}, tg, now); len(p.Files) != 0 {
			t.Errorf("%s: 물음을 썼다", name)
		}
	}
}
