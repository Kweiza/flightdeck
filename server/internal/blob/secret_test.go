package blob

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

// utf16le 는 s 를 UTF-16 LE 바이트로 바꾼다(BOM 포함).
func utf16le(s string) string {
	out := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u), byte(u>>8))
	}
	return string(out)
}

const awsValue = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" // 40자 base64 꼴(문서 예시 값)

// secretHeads 는 내용 머리 말뭉치다(표 · 대조 시험이 같이 쓴다). want 는 손으로 박은 판정이다.
var secretHeads = []struct {
	head string
	want bool
}{
	{"-----BEGIN RSA PRIVATE KEY-----\nMIIE", true},
	{"-----BEGIN OPENSSH PRIVATE KEY-----\nb3Bl", true},
	{"-----BEGIN PRIVATE KEY-----\n", true},
	{"-----BEGIN ENCRYPTED PRIVATE KEY-----\n", true},
	{"-----BEGIN EC PRIVATE KEY-----\n", true},
	{"-----BEGIN PGP PRIVATE KEY BLOCK-----\n", true},
	{"\xef\xbb\xbfnotes\n\n-----BEGIN DSA PRIVATE KEY-----\n", true}, // 머리 안 어디든
	{"---- BEGIN SSH2 ENCRYPTED PRIVATE KEY ----\n", true},
	{"PuTTY-User-Key-File-3: ssh-ed25519\n", true},
	{"# created: x\nAGE-SECRET-KEY-1" + strings.Repeat("Q", 58) + "\n", true},
	{"AGE-SECRET-KEY-1" + strings.Repeat("Q", 57) + "\n", false}, // 값 길이가 모자란다
	{"[default]\nAWS_Secret_Access_Key = " + awsValue + "\n", true},
	{"aws_secret_access_key:\"" + awsValue + "\"", true},
	{"aws_secret_access_key = " + awsValue[:39] + "\n", false}, // 값 꼴이 아니다(39자)
	{"export AWS_SECRET_ACCESS_KEY=$X  # 이름만", false},          // 변수 이름만
	{"-----BEGIN PUBLIC KEY-----\n", false},
	{"-----BEGIN CERTIFICATE-----\n", false},
	{"-----BEGIN rsa private key-----\n", false}, // PEM 머리는 대문자뿐
	{"\x89PNG\r\n\x1a\n-----BEGIN", false},
	{"", false},
	{"aws_ſecret_access_key = " + awsValue, false}, // 긴 s - 유니코드 접기로 넓히지 않는다(board.py 와 같게)
	// UTF-16: 글자마다 NUL - NUL 을 뺀 머리로 잰다
	{utf16le("-----BEGIN RSA PRIVATE KEY-----\n"), true},
	{utf16le("plain notes\n"), false},
	// 경계 걸침: 표지가 HeadLen(512) 안에서 시작하면 끝이 512 를 넘어도 잡는다, 512 에서 시작하면 아니다
	{strings.Repeat("a", 500) + "-----BEGIN PRIVATE KEY-----", true},
	{strings.Repeat("a", 511) + "-----BEGIN OPENSSH PRIVATE KEY-----", true},
	{strings.Repeat("a", 512) + "-----BEGIN PRIVATE KEY-----", false},
	{strings.Repeat("a", 560) + "-----BEGIN PRIVATE KEY-----", false},                             // 읽는 폭 안이어도 512 뒤 시작
	{strings.Repeat("\x00", 20) + strings.Repeat("a", 500) + "-----BEGIN PRIVATE KEY-----", true}, // NUL 을 빼면 512 안
}

// TestSecretHeadTable 은 손으로 박은 판정을 잰다.
func TestSecretHeadTable(t *testing.T) {
	for _, c := range secretHeads {
		if got := SecretHead([]byte(c.head)); got != c.want {
			t.Errorf("%q: %v, 기대 %v", c.head, got, c.want)
		}
	}
	if HeadScanLen < HeadLen+77 { // 가장 긴 갈래(BEGIN · 낱말 넷)가 HeadLen-1 에서 시작해도 끝까지 읽힌다
		t.Fatalf("읽는 폭 %d 이 가장 긴 표지를 못 덮는다", HeadScanLen)
	}
	long := strings.Repeat("a", 511) + "-----BEGIN ABCDEFGHIJ ABCDEFGHIJ ABCDEFGHIJ ABCDEFGHIJ PRIVATE KEY BLOCK-----"
	if !SecretHead([]byte(long)) {
		t.Fatal("가장 긴 표지가 511 에서 시작하면 잡아야 한다")
	}
}

// TestSecretHeadMatchesBoardPy 는 내용 머리 판정이 board.py secret_head 와 한 벌인지 같은 말뭉치(바이트 그대로)로 맞댄다(파이썬이 없으면
// 실패 - 건너뛰면 두 판이 조용히 갈린다).
func TestSecretHeadMatchesBoardPy(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 가 없다 - 내용 머리 대조를 못 한다")
	}
	heads := [][]byte{}
	for _, c := range secretHeads {
		heads = append(heads, []byte(c.head))
	}
	heads = append(heads, []byte(strings.Repeat("a", 511)+"-----BEGIN ABCDEFGHIJ ABCDEFGHIJ ABCDEFGHIJ ABCDEFGHIJ PRIVATE KEY BLOCK-----"))
	in, _ := json.Marshal(map[string]any{"heads": heads}) // []byte 는 base64 로 간다
	cmd := exec.Command(py, "-I", "-B", "-c", `
import base64, json, sys
sys.path.insert(0, sys.argv[1])
import board
req = json.load(sys.stdin)
print(json.dumps({"got": [board.secret_head(base64.b64decode(h)) for h in req["heads"]], "len": board.HEAD_LEN, "scan": board.HEAD_SCAN_LEN}))
`, filepath.Join("..", "..", "..", "board"))
	cmd.Stdin = strings.NewReader(string(in))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("board.py 를 못 돌렸다: %v", err)
	}
	var want struct {
		Got       []bool
		Len, Scan int
	}
	if err := json.Unmarshal(out, &want); err != nil || len(want.Got) != len(heads) {
		t.Fatalf("파이썬 답을 못 읽었다(%v): %s", err, out)
	}
	if want.Len != HeadLen || want.Scan != HeadScanLen {
		t.Fatalf("폭이 다르다: board.py %d/%d · Go %d/%d", want.Len, want.Scan, HeadLen, HeadScanLen)
	}
	for i, h := range heads {
		if got := SecretHead(h); got != want.Got[i] {
			t.Errorf("%q: Go %v · board.py %v", h, got, want.Got[i])
		}
	}
}
