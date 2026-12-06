package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 커밋 뒤 신호와 기기 스트림의 읽기(GET /api/v1/stream). 쓰기 트랜잭션이 신호 재료를 모으고(새 알림을 받은 계정 · 끝낸 자격증명 · 계획을
// 다시 잴 계정 · 새 임대를 받은 기기), runTx 의 끝
// 갈래가 **예약 이벤트 흘리기보다 먼저** 듣는 이(api 의 허브)에게 넘긴다. 신호는 「다시 읽어라 · 이 주체의 열린 스트림을 닫아라」일 뿐 데이터가
// 아니다 - 정본은 원장의 행이다.

// EndKind 는 끝난 자격증명의 갈래다 - 허브가 열린 스트림을 고르는 열쇠의 종류다.
type EndKind string

const (
	// EndMachine 은 기기 철회다: 그 기기의 스트림 전부.
	EndMachine EndKind = "machine"
	// EndAccount 는 계정 끄기 · 역할 바꾸기다: 그 계정의 스트림 전부.
	EndAccount EndKind = "account"
	// EndDeviceToken 은 기기 토큰 교체다: (기기, 그 Tx 가 실제로 덮어쓴 옛 지문)이 정확히 맞는 스트림만 - 겹친 교체의 통지가 역순으로 와도
	// 새 토큰의 스트림은 안 맞는다.
	EndDeviceToken EndKind = "device_token"
	// EndWebSession 은 화면 세션 지우기(로그아웃 · 재설정)다: 그 세션의 스트림.
	EndWebSession EndKind = "web_session"
)

// 끊긴 쪽이 받는 사유(CredentialEnd.Reason). 와이어의 `: bye <사유>` 와 지표 라벨이 이 글을 그대로 쓴다.
const (
	// EndRevoked 는 자격증명이 끝났다는 것이다 - 다시 붙으면 401.
	EndRevoked = "revoked"
	// EndReplaced 는 같은 기기의 토큰이 새것으로 갈렸다는 것이다 - 옛 토큰으로 다시 붙으면 401, 새 토큰으로 붙어라.
	EndReplaced = "replaced"
	// EndReauth 는 자격증명은 그대로이고 그 주체의 자격(역할)이 바뀌었다는 것이다 - 같은 토큰으로 다시 붙으면 새 자격으로 받는다.
	EndReauth = "reauth"
)

// CredentialEnd 는 쓰기 하나가 끝낸(또는 바꾼) 자격증명이다.
type CredentialEnd struct {
	Kind EndKind
	// ID 는 기기 id · 계정 id · 화면 세션 지문이다. 비면 아무것도 안 고른다.
	ID string
	// Token 은 EndDeviceToken 의 덮어쓴 옛 지문이다(원값이 아니다). 비면 아무것도 안 고른다.
	Token  string
	Reason string
	// Gen 은 역할 바꾸기(EndAccount · EndReauth)의 세대다 - 이 프로세스 안에서 전역 쓰기 잠금 아래 내므로 커밋 순서로 오른다. 그 세대보다 앞서
	// 인가된 스트림만 고른다(늦게 온 옛 신호가 새 역할로 연 연결을 끊지 않게). 0 이면 세대를 안 따진다(철회 · 끄기 · 교체 · 로그아웃).
	Gen int64
}

// CommitSignal 은 끝난 쓰기 트랜잭션 하나의 신호다.
type CommitSignal struct {
	// Wake 는 이 Tx 가 알림 대상을 넣은 계정이다(정렬 · 중복 없음). 저장점에서 되감긴 Notify 도 남는다 - 헛깨움이라 무해하다.
	Wake []string
	// Ends 는 이 Tx 가 끝낸 자격증명이다.
	Ends []CredentialEnd
	// Plan 은 이 Tx 뒤 계획(어느 세션에 울릴지)을 다시 잴 계정이다(정렬 · 중복 없음): ledger 알림을 쓴 Tx 의 받는 계정, 끝값을 적은
	// (settled 항목이 있는) 보고 Tx 의 계정, 세션 목록 PUT 이 구성원을 바꾸거나 · 관측을 하나라도 올리거나 · 차지로 세대를 바꾼 기기의
	// 계정(그 기기에서 끝낸 시도의 계정 포함), 기기를 새로 철회한 Tx 의 그 기기에 planned 가 걸린 계정. 계획 Tx 자신은 싣지 않는다(제 신호로
	// 다시 돌지 않게).
	Plan []string
	// WakePlan 은 이 Tx 가 새 planned(새 시도 · 같은 id 재임대)를 쓴 기기다(정렬 · 중복 없음) - 그 기기의 스트림에 「계획 다시 읽기」.
	WakePlan []string
	// Uncertain 은 커밋 결과를 모른다는 것이다(커밋 왕복 중 네트워크 · 문맥 끝). 그래도 낸다: 끊기는 보수적으로(다시 붙으면 게이트가 가른다),
	// 깨움은 헛깨움으로(스트림이 다시 읽는다).
	Uncertain bool
	// At 은 신호를 낸 때다(신호 → flush 지표의 기준).
	At time.Time
}

// CommitListener 는 신호를 받는 쪽이다. 끊은 스트림 수를 돌려준다 - 철회 응답의 streams_cut 이 이 값이다(셈의 자리는 하나).
// 커밋 길에서 불리므로 막지 않아야 한다.
type CommitListener func(CommitSignal) int

// PrepareListener 는 자격증명 끝을 실은 쓰기 Tx 가 본문을 마치고 **COMMIT 을 보내기 직전**에 불린다 - 그 끝이 고르는 열린 스트림의 새 프레임 ·
// 승격을 멈춘다(끝 보류). 돌려준 settle 은 결말이 정해진 뒤 한 번 불린다: 커밋 · 결과 불명이면 신호(끊기) **뒤**, 확정 롤백이면 신호 없이.
// 그래서 커밋 왕복이 늦어도 그사이 새 프레임이 안 나간다(1초 약속의 시계는 이 표지부터다). 전역 쓰기 잠금 안에서 불리므로 막지 않아야 한다.
type PrepareListener func(ends []CredentialEnd) (settle func())

type commitListeners struct {
	mu       sync.Mutex
	fns      []CommitListener
	prepares []PrepareListener
}

// OnCommit 은 커밋 뒤 신호를 받을 쪽을 단다(fd serve 의 표면 하나 - 시험은 표면마다).
func (s *Store) OnCommit(fn CommitListener) {
	s.listeners.mu.Lock()
	s.listeners.fns = append(s.listeners.fns, fn)
	s.listeners.mu.Unlock()
}

// OnPrepare 는 끝 보류를 받을 쪽을 단다(OnCommit 과 짝 - 같은 표면이 단다).
func (s *Store) OnPrepare(fn PrepareListener) {
	s.listeners.mu.Lock()
	s.listeners.prepares = append(s.listeners.prepares, fn)
	s.listeners.mu.Unlock()
}

// txOutcome 은 쓰기 트랜잭션의 결말이다.
type txOutcome int

const (
	outcomeCommitted txOutcome = iota
	// outcomeRolledBack 은 확정 롤백이다: 본문 오류 · 커밋을 안 보낸 망가진 Tx · 서버가 ROLLBACK · SQLSTATE 로 답한 커밋.
	outcomeRolledBack
	// outcomeUnknown 은 커밋 결과 불명이다: 커밋을 보냈는데 답을 못 받았다(DB 는 커밋했을 수 있다).
	outcomeUnknown
)

// commitOutcome 은 실패한 커밋의 결말이다. 순수 함수다. **서버가 트랜잭션을 확실히 버렸다고 답한 것만** 확정 롤백이다: 드라이버의 ROLLBACK 답
// (pgx.ErrTxCommitRollback)과 rolledBackStates 의 SQLSTATE. 그 밖(연결 예외 08xxx - 08007 「트랜잭션 결과 불명」 포함 · 서버 종료 · 내부 오류 ·
// 40003 문장 완료 불명 · 네트워크 · EOF · 문맥 끝 · 모르는 오류)은 불명이다 - 불명을 롤백으로 접으면 커밋된 철회의 끊기가 사라진다.
func commitOutcome(err error) txOutcome {
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		return outcomeRolledBack
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && rolledBackState(pe.Code) {
		return outcomeRolledBack
	}
	return outcomeUnknown
}

// rolledBackState 는 COMMIT 에 대한 답이 「트랜잭션을 버렸다」로 확정되는 SQLSTATE 인가다. 순수 함수다. 무결성(23 - 지연 제약) · 데이터(22) ·
// 문법 · 권한(42) · 잘못된 Tx 상태(25 - 중단된 Tx 25P02) · 잘못된 Tx 끝(2D) · Tx 롤백(40000 · 40001 직렬화 · 40002 · 40P01 교착). 40003(문장 완료
// 불명)은 이름 그대로 불명이라 뺀다.
func rolledBackState(code string) bool {
	switch code {
	case "40000", "40001", "40002", "40P01":
		return true
	}
	switch {
	case len(code) != 5:
		return false
	case strings.HasPrefix(code, "23"), strings.HasPrefix(code, "22"), strings.HasPrefix(code, "42"), strings.HasPrefix(code, "25"),
		strings.HasPrefix(code, "2D"):
		return true
	}
	return false
}

// EndCredential 은 이 쓰기가 끝낸 자격증명을 적는다 - 커밋 뒤(또는 결과 불명) 그 주체의 열린 스트림이 끊긴다. 확정 롤백이면 아무 일도 없다.
func (t *Tx) EndCredential(e CredentialEnd) { t.ends = append(t.ends, e) }

// wakeAccounts 는 이 Tx 가 알림 대상을 넣은 계정을 적는다(Notify).
func (t *Tx) wakeAccounts(accounts []string) {
	addSignal(&t.wake, accounts)
}

// planAccounts 는 이 Tx 뒤 계획을 다시 잴 계정을 적는다(CommitSignal.Plan). 빈 글은 건너뛴다.
func (t *Tx) planAccounts(accounts []string) {
	addSignal(&t.plan, accounts)
}

// wakePlanMachines 는 이 Tx 가 새 planned 를 쓴 기기를 적는다(CommitSignal.WakePlan). 빈 글은 건너뛴다.
func (t *Tx) wakePlanMachines(machines []string) {
	addSignal(&t.planMachines, machines)
}

func addSignal(set *map[string]struct{}, ids []string) {
	for _, id := range ids {
		if id == "" {
			continue
		}
		if *set == nil {
			*set = map[string]struct{}{}
		}
		(*set)[id] = struct{}{}
	}
}

// sortedKeys 는 신호 집합의 정렬된 목록이다(비었으면 nil).
func sortedKeys(set map[string]struct{}) []string {
	var out []string
	for k := range set {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// prepare 는 COMMIT 을 보내기 직전에 runTx 가 부른다: 이 Tx 가 끝낸 자격증명이 있으면 보류 듣는 이들을 부르고 풀기를 쥔다(끝 보류).
func (t *Tx) prepare() {
	if len(t.ends) == 0 {
		return
	}
	t.s.listeners.mu.Lock()
	fns := slices.Clone(t.s.listeners.prepares)
	t.s.listeners.mu.Unlock()
	for _, fn := range fns {
		if settle := fn(t.ends); settle != nil {
			t.settles = append(t.settles, settle)
		}
	}
}

// finish 는 쓰기 Tx 의 끝 갈래다: 신호가 먼저, 끝 보류 풀기가 그다음(끊을 스트림은 이미 끝 표시가 됐다), 예약 이벤트 흘리기(최대
// DeferredFlushBudget)가 뒤다 - 흘리기 뒤에 끊으면 철회가 커밋된 뒤 몇 초 동안 옛 스트림이 산다. 예약 이벤트의 tx_outcome 은 결과 불명을
// 실패로 적는 옛 뜻 그대로다.
func (t *Tx) finish(o txOutcome) {
	t.uncertain = o == outcomeUnknown
	if o == outcomeCommitted {
		attachReportOf(t.ctx).merge(t.attRefs)
	}
	if o != outcomeRolledBack {
		t.signal(o == outcomeUnknown)
	}
	for _, settle := range t.settles {
		settle()
	}
	t.settles = nil
	t.flushDeferred(o == outcomeCommitted)
}

// signal 은 모은 재료를 듣는 이에게 넘긴다. 재료가 없으면 부르지 않는다.
func (t *Tx) signal(uncertain bool) {
	if len(t.wake) == 0 && len(t.ends) == 0 && len(t.plan) == 0 && len(t.planMachines) == 0 {
		return
	}
	sig := CommitSignal{Ends: t.ends, Uncertain: uncertain, At: time.Now(), Wake: sortedKeys(t.wake), Plan: sortedKeys(t.plan),
		WakePlan: sortedKeys(t.planMachines)}
	t.s.listeners.mu.Lock()
	fns := slices.Clone(t.s.listeners.fns)
	t.s.listeners.mu.Unlock()
	for _, fn := range fns {
		t.streamsCut += fn(sig)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 기기 스트림의 읽기 - 단발 연결 하나, 쓰기 잠금 0
// ─────────────────────────────────────────────────────────────────────────────

// StreamRead 는 스트림 한 번의 DB 일이다: 풀에서 연결 하나를 쥐고(got 이 그 자리에서 불린다 - 자리 얻기 지표의 끝) **그 연결로** fn 을 돌린 뒤
// 곧 놓는다. 트랜잭션도 잠금도 없다 - 문장 하나씩이다. fn 은 행을 메모리로 다 읽고 돌아와야 한다(쓰기는 반환 뒤에 - 네트워크가 느린 소비자가
// 연결을 쥐지 않게).
func (s *Store) StreamRead(ctx context.Context, got func(), fn func(Reader) error) error {
	c, err := s.db.pin(ctx)
	if err != nil {
		return fmt.Errorf("스트림 읽기 연결을 못 얻었다: %w", err)
	}
	defer c.Close()
	if got != nil {
		got()
	}
	return fn(c)
}

// StreamNote 는 기기 스트림의 notify 한 줄의 재료다(본문 · 제목 없음).
type StreamNote struct {
	ID            int64
	Project, Item string
	RingBy        string
}

// StreamHeadIn 은 계정 account 의 머리 - 그 계정 대상의 가장 큰 알림 번호(상태 무관, 없으면 0)다. 다른 계정의 번호는 안 본다.
func StreamHeadIn(ctx context.Context, r Reader, account string) (int64, error) {
	var h int64
	if err := r.QueryRowContext(ctx, `SELECT coalesce(max(notification_id), 0) FROM notification_target WHERE account_id = ?`,
		account).Scan(&h); err != nil {
		return 0, fmt.Errorf("스트림 머리 조회 실패: %w", err)
	}
	return h, nil
}

// StreamPage 는 스트림 쪽 하나의 물음이다: After < 번호(Upto 가 0 보다 크면 ≤ Upto), 열린 것(확인 · 처리됨 둘 다 아닌 것), 번호 오름 Limit 개.
type StreamPage struct {
	After, Upto int64
	Limit       int
}

// StreamPageIn 은 계정 account 의 쪽 하나다. 초기 재생(Upto = 머리, Limit 201)과 깨움 뒤 읽기(Upto 0, Limit 100)가 같은 이 문장을 쓴다.
func StreamPageIn(ctx context.Context, r Reader, account string, q StreamPage) ([]StreamNote, error) {
	where := ` WHERE t.account_id = ? AND t.notification_id > ? AND t.acked_at IS NULL AND t.handled_at IS NULL`
	args := []any{account, q.After}
	if q.Upto > 0 {
		where += ` AND t.notification_id <= ?`
		args = append(args, q.Upto)
	}
	args = append(args, q.Limit)
	out := []StreamNote{}
	err := eachRow(ctx, r, `SELECT t.notification_id, n.project, n.item_id, n.ring_by
		FROM notification_target t JOIN notification n ON n.id = t.notification_id`+where+` ORDER BY t.notification_id LIMIT ?`, args,
		"스트림 쪽", func(rs *rowSet) error {
			var n StreamNote
			if err := rs.Scan(&n.ID, &n.Project, &n.Item, &n.RingBy); err != nil {
				return err
			}
			out = append(out, n)
			return nil
		})
	return out, err
}
