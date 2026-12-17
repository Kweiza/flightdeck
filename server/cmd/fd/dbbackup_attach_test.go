package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// 매일 덤프 뒤의 첨부 사본(deploy/db-backup.sh 의 copy_attachments, README 「첨부 백업 · 되살리기」)을 잰다. 덤프가 성공한 tick 에서만,
// 가장 새 덤프 이름이 표지와 다를 때만 뜨고, LEDGER · LIMITS · 이름 규칙에 맞는 sha256/ 파일만 싣는다.

const (
	attSHA1 = "ab" + "cd" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"
	attSHA2 = "ef" + "01" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"
)

func attRel(sha string) string { return filepath.Join("sha256", sha[0:2], sha[2:4], sha) }

// withAttachments 는 rig 에 첨부 자리 원천 하나를 붙이고 그 뿌리를 낸다. 싣지 말아야 할 것(훑기 표지 · 잠금 · 올리는 중 · 열람에서 뺀
// 바이트 · 격리본 · 이름 규칙 밖 파일)을 함께 둔다.
func withAttachments(t *testing.T, r *dbBackupRig) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "attachments")
	files := map[string]string{
		"LEDGER":                            "ledger-1\n",
		"LIMITS":                            "total=1\nimage=1\nvideo=1\nfile=1\n",
		"SECRETSCAN":                        "1\n",
		".lock":                             "",
		"tmp/up-123":                        "half",
		"held/" + attSHA2:                   "-----BEGIN PRIVATE KEY-----",
		"orphan/" + attSHA2 + "-1700000000": "orphan",
		attRel(attSHA1):                     "bytes-1",
		"sha256/ab/cd/notes.txt":            "not a blob",
	}
	for rel, body := range files {
		p := filepath.Join(src, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.env = append(r.env, "FD_DB_BACKUP_ATTACH_SRC="+src)
	return src
}

func (r *dbBackupRig) attCopy() string { return filepath.Join(r.dirOf(r.db), "attachments") }

func (r *dbBackupRig) attStamp() string {
	b, err := os.ReadFile(filepath.Join(r.dirOf(r.db), "fd-attachments.stamp"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// attFiles 는 사본 자리의 파일(상대 이름)을 모두 낸다.
func (r *dbBackupRig) attFiles() []string {
	r.t.Helper()
	var out []string
	root := r.attCopy()
	_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// TestDBBackupCopiesAttachmentsAfterTheDump 는 덤프가 성공하면 그 뒤에 첨부 사본을 뜨고, 싣는 것은 LEDGER · LIMITS · 이름 규칙에 맞는
// 바이트뿐이며, 표지에 그 덤프 이름을 적는지 잰다.
func TestDBBackupCopiesAttachmentsAfterTheDump(t *testing.T) {
	r := newDBBackupRig(t)
	withAttachments(t, r)
	rc, out := r.run("ok", "once")
	if rc != 0 {
		t.Fatalf("once 가 rc=%d:\n%s", rc, out)
	}
	dumps := r.dailies()
	if len(dumps) != 1 {
		t.Fatalf("덤프가 %v 다", dumps)
	}
	want := []string{"LEDGER", "LIMITS", attRel(attSHA1)}
	slices.Sort(want)
	if got := r.attFiles(); !slices.Equal(got, want) {
		t.Fatalf("사본 자리의 파일이 %v 다 - %v 여야 한다(SECRETSCAN · .lock · tmp · held · orphan · 이름 밖 파일은 싣지 않는다)", got, want)
	}
	if b, _ := os.ReadFile(filepath.Join(r.attCopy(), attRel(attSHA1))); string(b) != "bytes-1" {
		t.Errorf("사본 바이트가 %q 다", b)
	}
	if got := r.attStamp(); got != dumps[0] {
		t.Errorf("사본 표지가 %q 다 - 앞선 덤프 %s 여야 한다", got, dumps[0])
	}
	mustContain(t, "once 의 출력", out, "첨부 사본을 떴다", "새로 옮긴 바이트 1개")
	if rc, out := r.run("ok", "check"); rc != 0 {
		t.Fatalf("덤프 · 사본이 막 떠졌는데 check 가 rc=%d:\n%s", rc, out)
	}
}

// TestDBBackupSkipsAttachmentsWhenTheDumpFails 는 덤프 단계가 실패한 tick 에서는 사본을 뜨지 않는지 잰다 - 덤프 뒤에만 뜬다.
func TestDBBackupSkipsAttachmentsWhenTheDumpFails(t *testing.T) {
	r := newDBBackupRig(t)
	withAttachments(t, r)
	if rc, out := r.run("fail", "once"); rc != 1 {
		t.Fatalf("실패한 덤프의 once 가 rc=%d:\n%s", rc, out)
	}
	if got := r.attFiles(); len(got) != 0 {
		t.Fatalf("덤프가 실패했는데 첨부 사본을 떴다: %v", got)
	}
	if r.attStamp() != "" {
		t.Fatal("덤프가 실패했는데 사본 표지가 생겼다")
	}
}

// TestDBBackupCopiesAttachmentsOncePerDump 는 같은 덤프 뒤에는 다시 안 뜨고(표지), 새 덤프 뒤에는 새 바이트만 더하며 화면이 지운 LIMITS
// 를 사본에서도 지우는지 잰다. 이미 있는 바이트 파일은 다시 쓰지 않는다(내용 주소).
func TestDBBackupCopiesAttachmentsOncePerDump(t *testing.T) {
	r := newDBBackupRig(t)
	src := withAttachments(t, r)
	if rc, out := r.run("ok", "once"); rc != 0 {
		t.Fatalf("첫 once 가 rc=%d:\n%s", rc, out)
	}
	first := r.attStamp()
	p := filepath.Join(src, attRel(attSHA2))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("bytes-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(src, "LIMITS")); err != nil {
		t.Fatal(err)
	}
	// 같은 덤프(아직 때가 아니다) - 사본을 다시 뜨지 않는다.
	if rc, out := r.run("ok", "once"); rc != 0 {
		t.Fatalf("둘째 once 가 rc=%d:\n%s", rc, out)
	}
	if slices.Contains(r.attFiles(), attRel(attSHA2)) {
		t.Fatal("새 덤프 없이 사본을 다시 떴다 - 사본은 덤프마다 한 번이다")
	}
	// 새 덤프 뒤: 앞 덤프를 낡게 만들어 때를 오게 하고, 이미 있는 바이트는 다시 쓰지 않는 것을 표시로 잰다.
	old := filepath.Join(r.dirOf(r.db), first)
	at := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, at, at); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(r.attCopy(), attRel(attSHA1))
	if err := os.WriteFile(kept, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // 덤프 이름은 초 단위다
	if rc, out := r.run("ok", "once"); rc != 0 {
		t.Fatalf("셋째 once 가 rc=%d:\n%s", rc, out)
	}
	got := r.attFiles()
	if !slices.Contains(got, attRel(attSHA2)) {
		t.Errorf("새 덤프 뒤 새 바이트를 안 옮겼다: %v", got)
	}
	if slices.Contains(got, "LIMITS") {
		t.Errorf("원천에서 지운 LIMITS 가 사본에 남았다: %v", got)
	}
	if b, _ := os.ReadFile(kept); string(b) != "kept" {
		t.Errorf("이미 있던 바이트 파일을 다시 썼다(%q)", b)
	}
	if s := r.attStamp(); s == first || s == "" {
		t.Errorf("새 덤프 뒤 표지가 %q 다(앞 표지 %q)", s, first)
	}
}

// TestDBBackupRetriesAFailedAttachmentCopy 는 바이트 하나를 못 옮기면 표지를 안 바꾸고 1 로 끝나며(check 도 건강하지 않다), 고친 뒤
// 다음 tick 이 새 덤프 없이 다시 뜨는지 잰다.
func TestDBBackupRetriesAFailedAttachmentCopy(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 는 읽기 권한을 건너뛰어 못 읽는 파일을 못 만든다")
	}
	r := newDBBackupRig(t)
	src := withAttachments(t, r)
	blob := filepath.Join(src, attRel(attSHA1))
	if err := os.Chmod(blob, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(blob, 0o600) })
	rc, out := r.run("ok", "once")
	if rc != 1 {
		t.Fatalf("바이트를 못 옮긴 once 가 rc=%d - 1 이어야 한다:\n%s", rc, out)
	}
	mustContain(t, "once 의 출력", out, "첨부 사본에서 파일 1 개를 못 옮겼다")
	if r.attStamp() != "" {
		t.Fatal("사본이 실패했는데 표지를 적었다")
	}
	if rc, _ := r.run("ok", "check"); rc == 0 {
		t.Fatal("첨부 사본이 한 번도 안 떠졌는데 check 가 건강하다고 했다")
	}
	if err := os.Chmod(blob, 0o600); err != nil {
		t.Fatal(err)
	}
	if rc, out := r.run("ok", "once"); rc != 0 {
		t.Fatalf("고친 뒤 once 가 rc=%d:\n%s", rc, out)
	}
	if !slices.Contains(r.attFiles(), attRel(attSHA1)) || r.attStamp() == "" {
		t.Fatalf("고친 뒤 다시 뜨지 않았다: %v", r.attFiles())
	}
	if n := len(r.pgDumpCalls()); n != 1 {
		t.Errorf("다시 뜨려고 덤프를 또 떴다(pg_dump %d번)", n)
	}
	for _, n := range r.attFiles() {
		if strings.HasSuffix(n, ".fdpart") {
			t.Errorf("임시 파일이 남았다: %s", n)
		}
	}
}

// TestDBBackupWithoutAttachmentDir 는 첨부 원천이 없으면(첨부가 꺼진 서버 · 서버가 아직 자리를 안 만들었다) 덤프는 그대로 돌고 사본만
// 건너뛰며 check 도 덤프만 보는지 잰다.
func TestDBBackupWithoutAttachmentDir(t *testing.T) {
	r := newDBBackupRig(t)
	r.env = append(r.env, "FD_DB_BACKUP_ATTACH_SRC="+filepath.Join(t.TempDir(), "missing"))
	if rc, out := r.run("ok", "once"); rc != 0 {
		t.Fatalf("once 가 rc=%d:\n%s", rc, out)
	}
	if len(r.dailies()) != 1 || r.attStamp() != "" {
		t.Fatalf("덤프 %v · 표지 %q", r.dailies(), r.attStamp())
	}
	if rc, out := r.run("ok", "check"); rc != 0 {
		t.Fatalf("첨부 원천이 없는데 check 가 rc=%d:\n%s", rc, out)
	}
}
