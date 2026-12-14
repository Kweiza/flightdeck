package window

// 대화 비콘 - 하네스 프로세스 하나(창)가 마지막으로 연 대화(cc)다. SessionStart(clear) 가 「이 창의 /clear 전 대화」를 아는 유일한 길이다
// (훅 페이로드에는 앞 대화가 없다).
// <상태>/convs/<Key.FileName()>   (기계, 하네스 pid, 그 프로세스의 시작 시각) → 마지막 cc
//
// ★ 창 비콘(Beacon · <상태>/windows/)과 따로다. 창 비콘은 옛 판(MCP 가 심고 옛 linux 훅이 rekey 의 대상을 찾던 것)의 자취이고 지금 판은
//   심지도 읽지도 않는다(남은 파일은 SessionStart 의 가지치기가 죽은 창 것부터 치운다). 대화 비콘은 훅만 쓰고 MCP 는 읽기만 하며, 좌표의
//   시작 시각은 채팅 답의 창 식별과 같은 LaunchedOf 다(linux · darwin).
//   좌표 꼴(Key)과 파일 이름 규칙(FileName - 이스케이프)은 같은 한 벌을 쓴다.

// ConvBeaconV 는 대화 비콘의 판이다. 다른 판은 읽힌 것으로 안 본다(없음과 같다 - 옛 cc 를 모르면 배너 0줄).
const ConvBeaconV = 1

// ConvBeacon 은 대화 비콘 하나다. 좌표 칸은 파일 이름과 같은 값이어야 읽힌 것이다(PastConversation).
type ConvBeacon struct {
	V             int    `json:"v"`
	MachineID     string `json:"machine_id"`
	ClaudePID     int    `json:"claude_pid"`
	ClaudeStarted string `json:"claude_started"`
	CC            string `json:"cc"`
	// Host 는 이 비콘을 적은 프로세스의 호스트 판별자다(host.go - 없으면 옛 판). 그 부팅 · pid 이름공간(Host.Space)이 좌표의 넷째 축이다(Key) -
	// 판별자가 다른 파일은 이 창의 파일이 아니다. 옛 판 파일은 이 칸이 없어 넷째 축이 빈 옛 이름이고, 옛 판 fd 는 넷째 축이 붙은 이름의 파일을
	// 읽지도 다시 쓰지도 않는다(이름과 내용의 좌표가 안 맞는다).
	Host Host `json:"host,omitzero"`
}

// Key 는 이 비콘이 주장하는 좌표다(넷째 축은 판별자의 Space).
func (b ConvBeacon) Key() Key {
	return Key{MachineID: b.MachineID, ClaudePID: b.ClaudePID, Started: b.ClaudeStarted, Space: b.Host.Space()}
}

// ConvBeaconOf 는 좌표 k 의 창이 지금 대화 cc 를 연 비콘이다(적는 프로세스의 호스트 판별자 h - 그 Space 가 k.Space 여야 그 좌표의 비콘이다).
func ConvBeaconOf(k Key, h Host, cc string) ConvBeacon {
	return ConvBeacon{V: ConvBeaconV, MachineID: k.MachineID, ClaudePID: k.ClaudePID, ClaudeStarted: k.Started, CC: cc, Host: h}
}

// PastConversation 은 SessionStart 가 받은 출처 source, 이 창의 좌표 k, 이번 훅이 고치기 전에 읽은 비콘 prev(found 가 거짓이면 없음 · 못
// 읽음 · 다른 판)와 새 대화 cc 로 이 창의 /clear 전 대화를 낸다. 모르면 빈 글이다. 순수 함수다.
//
// ★ /clear 하나만이다: 하네스 pid 와 그 시작 시각은 /clear 를 넘어 같다(같은 프로세스). startup · resume · compact 는 앞 대화가 없거나 같은
// 대화이고, fork 는 원본을 페이로드가 안 싣는다 - 새 프로세스일 수도 있어 비콘으로 원본을 추측하지 않는다.
//
// ★ 좌표가 반쪽이거나 비콘 내용의 좌표가 이 창이 아니면(손상 · 남의 것) 모른다. 같은 pid 를 다른 프로세스가 다시 쓰면 시작 시각이 갈린다.
func PastConversation(source string, k Key, prev ConvBeacon, found bool, cc string) string {
	if source != "clear" || !found || !k.Valid() || prev.V != ConvBeaconV || prev.Key() != k || prev.CC == "" || prev.CC == cc {
		return ""
	}
	return prev.CC
}
