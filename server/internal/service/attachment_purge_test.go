package service

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관리자 첨부 지우기(Attachments.Purge): 세기는 아무것도 안 바꾸고, 확인은 본 셈으로 참조 · 첨부 행 · 바이트(제자리 · 격리본 · held/)를
// 지우며 감사 기록을 같은 Tx 에 남긴다. 판정은 관리자의 브라우저 로그인만이고 쓰기 Tx 안에서 다시 잰다.

// purgeAdmin 은 관리자 계정 adm 과 그 화면 세션을 원장에 두고, 그 세션의 주체 문맥을 낸다.
func purgeAdmin(t *testing.T, f *attFix) context.Context {
	t.Helper()
	rawExec(t, f.st,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('adm', 'adm', 'adm', 'admin', '2026-01-01T00:00:00.000000Z')`,
		`INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at)
			VALUES ('ws-adm', 'adm', '2026-01-01T00:00:00.000000Z', '2099-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z')`)
	return as(auth.Principal{Kind: auth.KindWeb, AccountID: "adm", Role: auth.RoleAdmin, WebSession: "ws-adm"})
}

// isNotFound 는 404 attachment_not_found 인가다.
func isNotFound(err error) bool {
	st, code := codeOf(err)
	return st == http.StatusNotFound && code == CodeNotFound
}

func (f *attFix) refs(t *testing.T, sha string) int {
	t.Helper()
	return countRows(t, f.st, `SELECT count(*) FROM attachment_ref WHERE sha256 = $1`, sha)
}

func (f *attFix) purgeEvents(t *testing.T) int {
	t.Helper()
	return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1`, store.EventAttachmentPurged)
}

// sharedRef 는 두 계정이 같은 바이트를 올리고 카드 둘이 참조하는 첨부다(행 2 · 참조 2).
func sharedRef(t *testing.T, f *attFix) string {
	t.Helper()
	body := pngOf(5000, 41)
	sha := shaHex(body)
	for _, p := range []auth.Principal{attA, attB} {
		if _, err := f.upload(p, body); err != nil {
			t.Fatal(err)
		}
	}
	f.refIn(t, attA, "k1", sha)
	f.refIn(t, attB, "k2", sha)
	return sha
}

func TestPurgeCountsThenDeletesRowsRefsAndBytes(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	sha := sharedRef(t, f)

	got, err := f.att.Purge(adm, sha, "실수로 올렸다", nil)
	if err != nil {
		t.Fatal(err)
	}
	c := got.Counts
	if got.Purged || c.Rows != 2 || c.Refs != 2 || c.Items != 2 || c.Judgments != 0 || c.ProjectCount != 1 || len(c.Projects) != 1 ||
		c.Projects[0] != "p" || c.Size != 5000 || !got.Bytes.Placed || got.Bytes.Held || got.Bytes.Orphans != 0 {
		t.Fatalf("세기 = %+v", got)
	}
	if f.rows(t, sha) != 2 || f.refs(t, sha) != 2 || !f.onDisk(sha) || f.purgeEvents(t) != 0 {
		t.Fatal("세기가 원장 · 바이트를 바꿨다")
	}

	got, err = f.att.Purge(adm, sha, "실수로 올렸다", &store.AttachmentPurgeCounts{Rows: 2, Refs: 2})
	if err != nil || !got.Purged || got.Refusal != "" {
		t.Fatalf("지우기 = %+v %v", got, err)
	}
	if f.rows(t, sha) != 0 || f.refs(t, sha) != 0 || f.onDisk(sha) {
		t.Fatalf("지운 뒤 행 %d · 참조 %d · 바이트 %v", f.rows(t, sha), f.refs(t, sha), f.onDisk(sha))
	}
	// 덤프 뒤 첨부 사본(db-backup)이 이 sha 를 사본에서도 지우도록 자리의 PURGED 에 적었다.
	if b, err := os.ReadFile(filepath.Join(f.dir, "PURGED")); err != nil || string(b) != sha+"\n" {
		t.Fatalf("PURGED = %q %v", b, err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1 AND payload::jsonb->>'sha256' = $2
		AND payload::jsonb->>'reason' = '실수로 올렸다' AND (payload::jsonb->>'refs')::int = 2 AND payload::jsonb->>'actor' <> ''
		AND payload::jsonb->>'`+store.TxOutcomeKey+`' = '`+store.TxCommitted+`'`, store.EventAttachmentPurged, sha); n != 1 {
		t.Fatalf("감사 기록 %d 줄(1)", n)
	}
	if used, err := f.att.Usage(context.Background()); err != nil || used != 0 {
		t.Fatalf("쓴 양 = %d %v (0)", used, err)
	}
	if _, err := f.att.Open(as(attA), sha); !isNotFound(err) {
		t.Fatalf("지운 첨부 열기 = %v (404)", err)
	}
	// 본문 줄이 남아 있어도 다시 채우기는 참조를 다시 세우지 않는다(첨부 행이 없다).
	if r, err := f.att.Refill(as(attA), RefillRequest{Project: "p", ItemID: "k1"}); err != nil || r.Added != 0 || f.refs(t, sha) != 0 {
		t.Fatalf("지운 뒤 다시 채우기 = %+v %v", r, err)
	}
	// 같은 sha 를 다시 지우려 하면 지울 것이 없다.
	if _, err := f.att.Purge(adm, sha, "다시", nil); !isNotFound(err) {
		t.Fatalf("지운 뒤 세기 = %v (404)", err)
	}
}

func TestPurgeRefusesWhenCountsChangedAfterConfirm(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	sha := sharedRef(t, f)
	f.refIn(t, attA, "k3", sha) // 확인 화면(행 2 · 참조 2)을 본 뒤에 선 참조

	got, err := f.att.Purge(adm, sha, "정리", &store.AttachmentPurgeCounts{Rows: 2, Refs: 2})
	if err != nil || got.Purged || got.Refusal == "" || got.Counts.Refs != 3 || got.Counts.Rows != 2 {
		t.Fatalf("바뀐 셈의 지우기 = %+v %v", got, err)
	}
	if f.rows(t, sha) != 2 || f.refs(t, sha) != 3 || !f.onDisk(sha) || f.purgeEvents(t) != 0 {
		t.Fatal("셈이 바뀐 지우기가 무언가를 지웠다")
	}
	if b, _ := os.ReadFile(filepath.Join(f.dir, "PURGED")); strings.Contains(string(b), sha) {
		t.Fatal("거절된 지우기가 PURGED 표지를 남겼다")
	}
	// 새 셈으로 확인하면 지운다.
	if got, err := f.att.Purge(adm, sha, "정리", &store.AttachmentPurgeCounts{Rows: 2, Refs: 3}); err != nil || !got.Purged {
		t.Fatalf("새 셈의 지우기 = %+v %v", got, err)
	}
}

// 비밀 꼴 훑기가 held/ 로 뺀 보관본과 격리본도 같은 지우기가 지우고, 행이 쥔 쓴 양을 푼다.
func TestPurgeDeletesHeldAndQuarantinedCopies(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	body := pngOf(3000, 42)
	sha := shaHex(body)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	f.refIn(t, attA, "k", sha)
	placed := filepath.Join(f.dir, "sha256", sha[:2], sha[2:4], sha)
	held := filepath.Join(f.dir, "held", sha)
	orphan := filepath.Join(f.dir, "orphan", sha+"-1700000000")
	if err := os.MkdirAll(filepath.Dir(held), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(placed, held); err != nil {
		t.Fatal(err)
	}

	got, err := f.att.Purge(adm, sha, "키 파일", nil)
	if err != nil || got.Bytes.Placed || !got.Bytes.Held || got.Bytes.Orphans != 1 || got.Counts.Rows != 1 {
		t.Fatalf("보관본 세기 = %+v %v", got, err)
	}
	if _, err := f.att.Purge(adm, sha, "키 파일", &store.AttachmentPurgeCounts{Rows: 1, Refs: 1}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{placed, held, orphan} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s 가 남았다: %v", filepath.Base(filepath.Dir(p)), err)
		}
	}
	if used, _ := f.att.Usage(context.Background()); used != 0 || f.rows(t, sha) != 0 {
		t.Fatalf("쓴 양 %d · 행 %d", used, f.rows(t, sha))
	}
}

// 행은 이미 없고 바이트만 남은 sha(커밋 결과 불명 뒤의 재시도)도 세어 지우고, 감사 기록을 남긴다.
func TestPurgeBytesOnlyRetry(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	sha := sharedRef(t, f)
	rawExec(t, f.st, `DELETE FROM attachment_ref`, `DELETE FROM attachment`)

	got, err := f.att.Purge(adm, sha, "마저", nil)
	if err != nil || !got.Counts.Empty() || !got.Bytes.Placed {
		t.Fatalf("바이트만 남은 세기 = %+v %v", got, err)
	}
	if got, err := f.att.Purge(adm, sha, "마저", &store.AttachmentPurgeCounts{}); err != nil || !got.Purged {
		t.Fatalf("바이트만 남은 지우기 = %+v %v", got, err)
	}
	if f.onDisk(sha) || f.purgeEvents(t) != 1 {
		t.Fatalf("바이트 %v · 감사 기록 %d", f.onDisk(sha), f.purgeEvents(t))
	}
}

func TestPurgeRefusals(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	sha := sharedRef(t, f)
	seen := &store.AttachmentPurgeCounts{Rows: 2, Refs: 2}
	unchanged := func(what string) {
		t.Helper()
		if f.rows(t, sha) != 2 || f.refs(t, sha) != 2 || !f.onDisk(sha) || f.purgeEvents(t) != 0 {
			t.Fatalf("%s: 거절된 지우기가 무언가를 바꿨다", what)
		}
	}
	var refused *auth.ScreenRefusedError
	for name, p := range map[string]auth.Principal{
		"관리자 계정의 기기 토큰": {Kind: auth.KindDevice, AccountID: "adm", MachineID: "m-a", Role: auth.RoleAdmin},
		"관리자 아닌 화면 세션":  {Kind: auth.KindWeb, AccountID: "a", Role: auth.RoleMember, WebSession: "ws-a"},
		"공용 토큰":         {Kind: auth.KindShared, Role: auth.RoleAdmin},
	} {
		for _, s := range []*store.AttachmentPurgeCounts{nil, seen} {
			if _, err := f.att.Purge(as(p), sha, "정리", s); !errors.As(err, &refused) {
				t.Fatalf("%s(확인 %v) = %v (거절)", name, s != nil, err)
			}
		}
		unchanged(name)
	}
	if st, code := codeOf(func() error { _, err := f.att.Purge(adm, sha, "  ", seen); return err }()); st != http.StatusBadRequest ||
		code != CodePurgeReason {
		t.Fatalf("빈 사유 = %d %s", st, code)
	}
	if st, code := codeOf(func() error { _, err := f.att.Purge(adm, "ABC", "정리", nil); return err }()); st != http.StatusBadRequest ||
		code != CodeBadSHA {
		t.Fatalf("꼴 아닌 sha = %d %s", st, code)
	}
	if _, err := f.att.Purge(adm, shaHex([]byte("없는 것")), "정리", nil); !isNotFound(err) {
		t.Fatalf("없는 sha = %v (404)", err)
	}
	unchanged("입력 거절")

	// 서비스 첫머리를 지난 뒤 화면 세션이 끝났으면 쓰기 Tx 의 재판정이 막는다.
	rawExec(t, f.st, `DELETE FROM web_session WHERE id_hash = 'ws-adm'`)
	if _, err := f.att.Purge(adm, sha, "정리", seen); err == nil {
		t.Fatal("끝난 화면 세션의 지우기가 섰다")
	}
	unchanged("끝난 세션")
}

// 보관 자리의 부모 마디가 링크(볼륨 밖)면 세기도 지우기도 409 attachment_purge_unsafe_place 로 서고, 원장 행 · 참조 · 바이트 · PURGED ·
// 감사 기록이 그대로다 - 원장 행을 지우기 전에 선다.
func TestPurgeRefusesALinkedPlaceBeforeTheLedger(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	sha := sharedRef(t, f)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, sha), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(f.dir, "held")
	if err := os.RemoveAll(held); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, held); err != nil {
		t.Skip("이 플랫폼은 링크를 못 만든다:", err)
	}
	for _, seen := range []*store.AttachmentPurgeCounts{nil, {Rows: 2, Refs: 2}} {
		_, err := f.att.Purge(adm, sha, "정리", seen)
		if st, code := codeOf(err); st != http.StatusConflict || code != CodePurgeUnsafePlace {
			t.Fatalf("링크 자리의 지우기(확인 %v) = %d %s (%v)", seen != nil, st, code, err)
		}
	}
	if f.rows(t, sha) != 2 || f.refs(t, sha) != 2 || !f.onDisk(sha) || f.purgeEvents(t) != 0 {
		t.Fatal("거절한 지우기가 원장 · 바이트를 바꿨다")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "PURGED")); !os.IsNotExist(err) {
		t.Fatalf("거절한 지우기가 PURGED 를 남겼다: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(outside, sha)); string(b) != "keep" {
		t.Fatal("볼륨 밖 파일이 다쳤다")
	}
}

// 내려가는 서버는 지우기를 받지 않는다(볼륨 일) - 세기는 읽기라 돈다.
func TestPurgeRefusedWhileDraining(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	sha := sharedRef(t, f)
	f.att.Drain()
	if _, err := f.att.Purge(adm, sha, "정리", nil); err != nil {
		t.Fatalf("드레인 중 세기 = %v", err)
	}
	if st, code := codeOf(func() error {
		_, err := f.att.Purge(adm, sha, "정리", &store.AttachmentPurgeCounts{Rows: 2, Refs: 2})
		return err
	}()); st != http.StatusServiceUnavailable || code != CodeDraining {
		t.Fatalf("드레인 중 지우기 = %d %s", st, code)
	}
	if f.rows(t, sha) != 2 || !f.onDisk(sha) {
		t.Fatal("드레인 중 지우기가 무언가를 지웠다")
	}
}
