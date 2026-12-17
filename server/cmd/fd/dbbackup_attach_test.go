package main

import (
	"os"
	"os/exec"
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

// attSHA3 은 원천 자리에 바이트가 없는 sha 다(덤프 뒤 사본 전에 지워졌거나 원천에 처음부터 없다).
const attSHA3 = "12" + "34" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"

// backupShells 는 스크립트를 돌릴 셸이다: sh(macOS 는 bash 의 sh 모드, Debian 은 dash)와, 있으면 dash(운영 이미지의 sh). 두 셸에서 같은
// 갈래가 서야 한다.
func backupShells(t *testing.T) []string {
	t.Helper()
	shells := []string{"sh"}
	if _, err := exec.LookPath("dash"); err == nil {
		shells = append(shells, "dash")
	}
	return shells
}

// withRefs 는 가짜 pg_restore 가 덤프의 attachment_ref 로 낼 COPY 블록을 둔다 - 칸 순서를 일부러 바꿔 sha256 자리를 머리에서 찾는지도 잰다.
func withRefs(t *testing.T, r *dbBackupRig, shas ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("SET statement_timeout = 0;\n\n")
	b.WriteString("COPY public.attachment_ref (project, item_id, judgment_id, sha256, name, created_at) FROM stdin;\n")
	for _, sha := range shas {
		b.WriteString("p\tk1\t\\N\t" + sha + "\tshot.png\t2026-01-01T00:00:00.000000Z\n")
	}
	b.WriteString("\\.\n\n")
	p := filepath.Join(t.TempDir(), "refs.sql")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	r.env = append(r.env, "FAKE_REFS="+p)
}

func appendPurged(t *testing.T, src string, shas ...string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(src, "PURGED"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, sha := range shas {
		if _, err := f.WriteString(sha + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

// TestDBBackupStampsOnlyWhenEveryReferenceIsCopied 는 덤프가 참조하는 sha 마다 바이트가 사본에 있거나, 관리자 지우기가 지운 것(원천 PURGED
// 에 있고 원천 sha256/ 에 없다)이거나, 원천 held/ 에 있을 때만 표지를 적는지 잰다. 하나라도 없으면 1 로 끝나고 표지가 없으며(check 도
// 건강하지 않다), 다음 확인이 새 덤프 없이 다시 본다. 덤프의 참조를 못 읽어도 표지를 안 적는다.
func TestDBBackupStampsOnlyWhenEveryReferenceIsCopied(t *testing.T) {
	for _, shell := range backupShells(t) {
		t.Run(shell, func(t *testing.T) {
			r := newDBBackupRig(t)
			r.shell = shell
			src := withAttachments(t, r)
			// attSHA1 은 사본에 실리고, attSHA2 는 held/ 에만 있고, attSHA3 은 원천 어디에도 없다.
			withRefs(t, r, attSHA1, attSHA2, attSHA3, attSHA1)
			rc, out := r.run("ok", "once")
			if rc != 1 {
				t.Fatalf("참조된 바이트 하나가 없는데 once 가 rc=%d - 1 이어야 한다:\n%s", rc, out)
			}
			mustContain(t, "once 의 출력", out, "첨부 1개의 바이트가 사본에 없다", attSHA3[:12])
			if r.attStamp() != "" {
				t.Fatal("참조된 바이트가 모자란데 표지를 적었다")
			}
			if rc, _ := r.run("ok", "check"); rc == 0 {
				t.Fatal("사본이 모자란데 check 가 건강하다고 했다")
			}
			// 관리자 지우기가 그 sha 를 지웠다(PURGED, 원천에 바이트 없음) - 다음 확인이 새 덤프 없이 표지를 적는다.
			appendPurged(t, src, attSHA3)
			if rc, out := r.run("ok", "once"); rc != 0 {
				t.Fatalf("지운 sha 를 받은 뒤 once 가 rc=%d:\n%s", rc, out)
			}
			if r.attStamp() == "" {
				t.Fatal("참조가 다 맞는데 표지가 없다")
			}
			if n := len(r.pgDumpCalls()); n != 1 {
				t.Errorf("다시 보려고 덤프를 또 떴다(pg_dump %d번)", n)
			}
		})
	}
}

// TestDBBackupDoesNotStampWhenTheReferencesCannotBeRead 는 덤프에서 참조를 못 읽으면(pg_restore 실패) 표지를 안 적는지 잰다.
func TestDBBackupDoesNotStampWhenTheReferencesCannotBeRead(t *testing.T) {
	for _, shell := range backupShells(t) {
		t.Run(shell, func(t *testing.T) {
			r := newDBBackupRig(t)
			r.shell = shell
			withAttachments(t, r)
			r.env = append(r.env, "FAKE_REFS="+filepath.Join(t.TempDir(), "missing.sql"))
			rc, out := r.run("ok", "once")
			if rc != 1 {
				t.Fatalf("참조를 못 읽었는데 once 가 rc=%d:\n%s", rc, out)
			}
			mustContain(t, "once 의 출력", out, "첨부 참조를 못 읽었다")
			if r.attStamp() != "" {
				t.Fatal("참조를 못 읽었는데 표지를 적었다")
			}
			for _, n := range r.names() {
				if strings.HasPrefix(n, "fd-attachments.list.") {
					t.Errorf("임시 목록이 남았다: %s", n)
				}
			}
		})
	}
}

// TestDBBackupDropsPurgedBytesFromTheCopy 는 관리자 지우기가 지운 sha(원천 PURGED 에 있고 원천 sha256/ 에 바이트가 없다)를 다음 확인이
// 새 덤프 · 표지와 무관하게 사본에서도 지우고, PURGED 에 있어도 원천에 바이트가 있는 sha(다시 올렸다 · 원천에서 아직 못 지웠다)는 두는지
// 잰다. PURGED 자체는 사본에 싣지 않는다.
func TestDBBackupDropsPurgedBytesFromTheCopy(t *testing.T) {
	for _, shell := range backupShells(t) {
		t.Run(shell, func(t *testing.T) {
			r := newDBBackupRig(t)
			r.shell = shell
			src := withAttachments(t, r)
			p2 := filepath.Join(src, attRel(attSHA2))
			if err := os.MkdirAll(filepath.Dir(p2), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p2, []byte("bytes-2"), 0o600); err != nil {
				t.Fatal(err)
			}
			if rc, out := r.run("ok", "once"); rc != 0 {
				t.Fatalf("첫 once 가 rc=%d:\n%s", rc, out)
			}
			stamp := r.attStamp()
			got := r.attFiles()
			if !slices.Contains(got, attRel(attSHA1)) || !slices.Contains(got, attRel(attSHA2)) {
				t.Fatalf("첫 사본이 %v 다", got)
			}
			// 관리자가 attSHA1 을 지웠다(원천에서 바이트가 사라졌다). attSHA2 는 PURGED 에 있지만 원천에 바이트가 있다(다시 올렸다).
			if err := os.Remove(filepath.Join(src, attRel(attSHA1))); err != nil {
				t.Fatal(err)
			}
			appendPurged(t, src, attSHA1, attSHA2, "not-a-sha")
			rc, out := r.run("ok", "once")
			if rc != 0 {
				t.Fatalf("지운 뒤 once 가 rc=%d:\n%s", rc, out)
			}
			got = r.attFiles()
			if slices.Contains(got, attRel(attSHA1)) {
				t.Fatalf("관리자가 지운 바이트가 사본에 남았다: %v", got)
			}
			if !slices.Contains(got, attRel(attSHA2)) {
				t.Fatalf("원천에 바이트가 있는 sha 를 사본에서 지웠다: %v", got)
			}
			if slices.Contains(got, "PURGED") {
				t.Fatalf("PURGED 를 사본에 실었다: %v", got)
			}
			mustContain(t, "once 의 출력", out, "관리자가 지운 첨부 1개를 사본에서도 지웠다")
			if s := r.attStamp(); s != stamp {
				t.Errorf("새 덤프 없이 표지가 바뀌었다(%q → %q)", stamp, s)
			}
			if n := len(r.pgDumpCalls()); n != 1 {
				t.Errorf("지우기를 따르려고 덤프를 또 떴다(pg_dump %d번)", n)
			}
		})
	}
}
