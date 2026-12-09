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

// utf16be 는 s 를 UTF-16 BE 바이트로 바꾼다(BOM 포함).
func utf16be(s string) string {
	out := []byte{0xfe, 0xff}
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u>>8), byte(u))
	}
	return string(out)
}

const awsValue = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" // 40자 base64 꼴(문서 예시 값)

// awsLongest 는 aws 갈래가 받는 가장 긴 꼴이다(이름 · 닫는 따옴표 · 공백 32 · 구분 · 공백 32 · 여는 따옴표 · 값 = 128 바이트).
var awsLongest = "aws_secret_access_key\"" + strings.Repeat(" ", 32) + "=" + strings.Repeat(" ", 32) + "\"" + awsValue

// beginLongest 는 BEGIN 갈래가 받는 가장 긴 꼴이다(77 바이트).
const beginLongest = "-----BEGIN ABCDEFGHIJ ABCDEFGHIJ ABCDEFGHIJ ABCDEFGHIJ PRIVATE KEY BLOCK-----"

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
	// aws: JSON(이름 뒤 닫는 따옴표) · YAML · export · 따옴표 · 대소문자 섞임 · 줄바꿈을 낀 공백
	{`{"AWS_SECRET_ACCESS_KEY": "` + awsValue + `"}`, true},
	{"{\n  \"aws_secret_access_key\" : \"" + awsValue + "\"\n}", true},
	{`{"Aws_Secret_Access_Key":"` + awsValue + `"}`, true},
	{"{'aws_secret_access_key': '" + awsValue + "'}", true}, // 파이썬 dict 꼴
	{"default:\n  aws_secret_access_key: " + awsValue + "\n", true},
	{"aws_secret_access_key: '" + awsValue + "'\n", true},
	{"export AWS_SECRET_ACCESS_KEY=" + awsValue + "\n", true},
	{"export aws_SECRET_access_KEY=\"" + awsValue + "\"\n", true},
	{"aws_secret_access_key\t=\t" + awsValue, true},
	{"\"aws_secret_access_key\":\r\n" + strings.Repeat(" ", 30) + "\"" + awsValue + "\"", true},
	{awsLongest, true},
	{"aws_secret_access_key\"" + strings.Repeat(" ", 33) + "= " + awsValue, false}, // 공백 상한(32)을 넘는다 - 읽는 폭을 묶는 상한
	{"aws_secret_access_key =" + strings.Repeat(" ", 33) + awsValue, false},
	// aws 통과: 값 없는 설명 문서
	{`{"AWS_SECRET_ACCESS_KEY": "<your secret access key>"}`, false},
	{"AWS_SECRET_ACCESS_KEY: 비밀 접근 키(값은 여기 적지 않는다)\n", false},
	{"export AWS_SECRET_ACCESS_KEY=\"${AWS_SECRET}\"\n", false},
	{"| AWS_SECRET_ACCESS_KEY | 40자 비밀 키 |\n", false},
	{"`AWS_SECRET_ACCESS_KEY`: `" + awsValue + "`", true}, // 마크다운 백틱
	{"`aws_secret_access_key` = " + awsValue, true},
	{"`AWS_SECRET_ACCESS_KEY`: 비밀 접근 키\n", false},
	{"aws_secret_access_key = ``" + awsValue, false}, // 따옴표는 하나만
	{`{"aws_secret_access_key": "` + awsValue[:39] + `"}`, false},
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
	// 가장 긴 표지(aws 128 · BEGIN 77)가 HeadLen-1 에서 시작해도 끝까지 읽힌다
	{strings.Repeat("a", 511) + awsLongest, true},
	{strings.Repeat("a", 511) + beginLongest, true},
	{utf16le("{\"AWS_SECRET_ACCESS_KEY\": \"" + awsValue + "\"}"), true},
	// UTF-16 경계: BOM 2 + 글자 254 × 2 = 원본 510 에서 시작하는 가장 긴 표지(aws 256 바이트 · BEGIN 154 바이트)의 끝까지 읽힌다(LE · BE)
	{utf16le(strings.Repeat("a", 254) + awsLongest), true},
	{utf16be(strings.Repeat("a", 254) + awsLongest), true},
	{utf16le(strings.Repeat("a", 254) + beginLongest), true},
	{utf16be(strings.Repeat("a", 254) + "-----BEGIN OPENSSH PRIVATE KEY-----"), true},
	// UTF-16 시작 자리는 NUL 을 뺀 머리에서 잰다 - 원본 514 시작이어도 잡는다(닫힌 쪽), NUL 을 빼도 512 뒤면 아니다
	{utf16le(strings.Repeat("a", 256) + "-----BEGIN PRIVATE KEY-----"), true},
	{utf16le(strings.Repeat("a", 600) + "-----BEGIN PRIVATE KEY-----"), false},
}

// TestSecretHeadTable 은 손으로 박은 판정을 잰다.
func TestSecretHeadTable(t *testing.T) {
	for _, c := range secretHeads {
		if got := SecretHead([]byte(c.head)); got != c.want {
			t.Errorf("%q: %v, 기대 %v", c.head, got, c.want)
		}
	}
	for _, m := range []string{awsLongest, beginLongest} { // 가장 긴 갈래가 HeadLen-1 에서 시작해도 끝까지 읽힌다
		if len(m) > HeadMarkerMax || HeadScanLen < HeadLen-1+2*len(m) { // UTF-16 은 글자마다 2 바이트
			t.Fatalf("읽는 폭 %d(표지 상한 %d) 이 가장 긴 표지(%d 바이트)를 못 덮는다", HeadScanLen, HeadMarkerMax, len(m))
		}
	}
	if len(awsLongest) != 128 || len(beginLongest) != 77 {
		t.Fatalf("가장 긴 표지 길이: aws %d · BEGIN %d", len(awsLongest), len(beginLongest))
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
