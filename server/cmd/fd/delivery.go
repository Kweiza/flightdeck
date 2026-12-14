package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 보드 답 전달의 훅 몫 - UserPromptSubmit 이 이 대화 몫 보드 답(notices asks.deliveries)을 수령 표지(#d<id>)와 함께 싣고 그 출력 시도를
// 로컬에 적는다(<id>.emit). 원장 보고(POST /api/v1/deliveries/{id}/emitted · /received)는 분리 자식이 한다 - UPS 는 원장에 안 쓴다.
//
// ★ 수령은 대화 기록(transcript)에 그 표지가 주입 기록(attachment.type hook_additional_context)으로 남았을 때만이다. 표지가 빠지는 것은
//   UPS 가 막혀 프롬프트 자체가 무효일 때뿐이라 「표지 있음 = 모델이 받음」이다. 못 읽거나 없으면 수령이 아니다(다음 프롬프트에 또 싣는다).
// ★ 출력은 모든 출처의 프롬프트(작업 알림 기상 턴 포함)에 싣는다 - 사람이 안 쳐도 닿게.

// deliveryMarker 는 보드 답 한 줄의 수령 표지다.
func deliveryMarker(id string) string { return "#d" + id }

// deliveryLine 은 보드 답 하나의 주입 한 줄이다. 묻기 카드가 아니면(받은 대화가 처리할 작업 카드) 처리 명령을 덧붙인다.
func deliveryLine(d service.AskDelivery, now time.Time) string {
	ago := now.Sub(d.ChosenAt).Round(time.Minute)
	if ago < time.Minute {
		ago = time.Minute
	}
	line := fmt.Sprintf("[fd 보드 답 %s] %s 「%s」 → %s (보드, %s 전)", deliveryMarker(d.ID), clip(d.Item, 80), clip(d.Title, 80),
		clip(d.Choice, 120), shortAgo(ago))
	if !d.Closes {
		line += " - 처리: fd pick " + clip(d.Item, 80)
	}
	return line
}

// shortAgo 는 지난 시간의 짧은 꼴이다(분 · 시간 · 일).
func shortAgo(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d분", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d시간", int(d/time.Hour))
	}
	return fmt.Sprintf("%d일", int(d/(24*time.Hour)))
}

// deliveryIDShape 는 전달 줄 id 꼴(16진 12자)인가다 - 파일 이름 · 표지로 쓰기 전에 잰다.
func deliveryIDShape(id string) bool {
	if len(id) != 12 {
		return false
	}
	for _, c := range id {
		if !isHexDigit(c) {
			return false
		}
	}
	return true
}

func isHexDigit(c rune) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' }

// emitRecord 는 보드 답 하나의 출력 시도 기록이다. Seqs 는 실은 접수 번호, Reported 는 원장에 출력 시도로 보고한 번호, Transcript · From 은
// 표지를 찾을 대화 기록과 처음 실은 때의 크기(그 앞에는 표지가 있을 수 없다), Cursor 는 표지를 못 찾고 다 읽은 자리(다음 찾기는 거기서 -
// 대화 기록이 markerScanMax 보다 자라도 같은 앞부분만 되풀이해 읽지 않는다), Session · SessionCC 는 보고할 대화, Endpoint 는 실은 실행의
// 서버 · 토큰 지문(endpointPrint - 같은 지문의 실행만 보고한다), Refused 는 받은 404 수(emitRefuseMax 에서 지운다)다. 기록의 나이는
// 처음 실은 접수(Seqs[0])의 시각이다 - 수정 시각은 보고 · 커서가 다시 써서 나이가 아니다.
type emitRecord struct {
	V          int      `json:"v"`
	ID         string   `json:"id"`
	Project    string   `json:"project"`
	Item       string   `json:"item"`
	Session    string   `json:"session"`
	SessionCC  string   `json:"session_cc"`
	Endpoint   string   `json:"endpoint,omitempty"`
	Transcript string   `json:"transcript,omitempty"`
	From       int64    `json:"from"`
	Cursor     int64    `json:"cursor,omitempty"`
	Seqs       []string `json:"seqs"`
	Reported   []string `json:"reported,omitempty"`
	Refused    int      `json:"refused,omitempty"`
}

// emitRefuseMax 는 출력 시도 기록 하나가 받는 전달 보고 404(그 대화에 없는 줄)의 상한이다(닿으면 기록을 지운다 - 거절이 되풀이되는 줄이
// 남지 않게). 훑기마다 한 번씩이라 몇 분 안에 닿는다. 처음 실은 접수 뒤 settleRetryAge 가 지난 줄은 거절 한 번에 지운다(나이 상한 - 옛 판이
// 다시 써 Refused 를 잃어도 선다). 403 은 상한 없이 그 기록만 지운다(dropRefusedEmit).
const emitRefuseMax = 3

// emitBorn 은 출력 시도 기록의 나이를 잴 시각(처음 실은 접수의 시각)이다. 실은 접수가 없으면 거짓이다.
func emitBorn(e emitRecord) (time.Time, bool) {
	if len(e.Seqs) == 0 || !turnSeqShape(e.Seqs[0]) {
		return time.Time{}, false
	}
	return turnSeqTime(e.Seqs[0]), true
}

// emitExpired 는 출력 시도 기록이 수명(turnKeepAge - 처음 실은 접수부터)을 넘었나다. 순수 함수다.
func emitExpired(e emitRecord, now time.Time) bool {
	born, ok := emitBorn(e)
	return ok && now.Sub(born) >= turnKeepAge
}

// recordEmits 는 이번 UPS(접수 seq)가 실을 보드 답의 출력 시도를 적는다(주입 **전** - 출력 시도의 기록이다). 폴더 잠금 아래 읽고-고쳐-쓴다.
func recordEmits(d *privDir, ds []service.AskDelivery, rec turnIntake, en turnEnrich) error {
	return withDirLock(d, turnLockWait, func() error {
		for _, del := range ds {
			name := del.ID + ".emit"
			var e emitRecord
			if err := readTurnJSON(d, name, &e); err != nil {
				e = emitRecord{V: turnRecordV, ID: del.ID, Project: del.Project, Item: del.Item, Transcript: rec.Transcript, From: rec.TranscriptSize}
			}
			e.Session, e.SessionCC, e.Endpoint = en.Session, en.SessionCC, rec.Endpoint
			e.Seqs = append(e.Seqs, rec.Seq)
			if err := writeTurnJSON(d, name, e); err != nil {
				return err
			}
		}
		return nil
	})
}

// markerScanMax 는 수령 표지를 찾을 때 대화 기록에서 읽는 바이트 상한이다(처음 실은 때의 크기부터).
const markerScanMax = 16 << 20

// findDeliveryMarkers 는 대화 기록 path 의 from 바이트 뒤 주입 기록(attachment.type hook_additional_context)에서 ids 의 수령 표지를 찾는다.
// 표지는 글자 경계까지 맞아야 한다(#d<id> 뒤가 16진 글자가 아님). 못 읽으면 오류다(수령 아님). 정규 파일만 연다(Lstat 로 재고 막히지 않는
// 열기 뒤 같은 파일인지 다시 잰다 - FIFO · 장치면 자식이 멈춘다), 읽는 동안 ctx 를 본다. 한 번에 markerScanMax 바이트까지 읽고, 다 읽은
// 온전한 줄(줄바꿈으로 끝남)의 끝 자리 next 를 함께 낸다 - 다음 찾기가 거기서 잇는다(쓰는 중인 마지막 줄은 다음에 다시 읽는다). from 이
// 지금 크기보다 크면(대화 기록이 줄었다) 처음부터 읽는다.
func findDeliveryMarkers(ctx context.Context, path string, from int64, ids []string) (map[string]bool, int64, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return nil, from, err
	}
	if !lfi.Mode().IsRegular() {
		return nil, from, errors.New("대화 기록이 정규 파일이 아니다")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|nonblockOpenFlag, 0)
	if err != nil {
		return nil, from, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		return nil, from, errors.New("대화 기록이 잰 뒤 바뀌었다")
	}
	if from > fi.Size() {
		from = 0
	}
	if from > 0 {
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			return nil, from, err
		}
	}
	found := map[string]bool{}
	next := from
	rd := bufio.NewReaderSize(io.LimitReader(f, markerScanMax), 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return nil, from, err
		}
		line, err := readMarkerLine(rd)
		if errors.Is(err, io.EOF) {
			break // 줄바꿈 없는 끝(쓰는 중인 줄 · 상한에서 잘린 줄)은 다음 찾기가 다시 읽는다
		}
		if err != nil {
			return nil, from, err
		}
		next += int64(len(line))
		if !strings.Contains(string(line), "hook_additional_context") || !strings.Contains(string(line), "#d") {
			continue
		}
		var row struct {
			Attachment struct {
				Type    string          `json:"type"`
				Content json.RawMessage `json:"content"`
			} `json:"attachment"`
		}
		if json.Unmarshal(line, &row) != nil || row.Attachment.Type != "hook_additional_context" {
			continue
		}
		var parts []string
		if json.Unmarshal(row.Attachment.Content, &parts) != nil {
			var one string
			if json.Unmarshal(row.Attachment.Content, &one) != nil {
				continue
			}
			parts = []string{one}
		}
		for _, p := range parts {
			for _, id := range ids {
				if markerIn(p, deliveryMarker(id)) {
					found[id] = true
				}
			}
		}
	}
	return found, next, nil
}

// markerLineMax 는 수령 표지를 찾을 때 한 줄로 읽는 바이트 상한이다(넘는 줄은 건너뛴다 - 주입 기록 줄은 이보다 훨씬 짧다).
const markerLineMax = 8 << 20

// readMarkerLine 은 rd 에서 줄바꿈까지 한 줄(줄바꿈 포함)을 읽는다. 줄바꿈 없이 끝나면 io.EOF 다(그 조각은 버린다). markerLineMax 를 넘는 줄은
// 끝까지 읽어 넘기고 내용 없이 길이만 맞는 빈 조각을 낸다(자리 셈이 맞게).
func readMarkerLine(rd *bufio.Reader) ([]byte, error) {
	var buf []byte
	n := 0
	for {
		chunk, err := rd.ReadSlice('\n')
		n += len(chunk)
		if len(buf)+len(chunk) <= markerLineMax {
			buf = append(buf, chunk...)
		} else {
			buf = nil
		}
		switch {
		case err == nil:
			if buf == nil {
				return make([]byte, n), nil // 너무 긴 줄 - 내용 없이 자리만
			}
			return buf, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		default:
			return nil, err
		}
	}
}

// markerIn 은 글 s 에 표지 m 이 글자 경계까지 있나다(뒤가 16진 글자면 더 긴 다른 표지다).
func markerIn(s, m string) bool {
	for i := strings.Index(s, m); i >= 0; {
		end := i + len(m)
		if end >= len(s) || !isHexDigit(rune(s[end])) {
			return true
		}
		j := strings.Index(s[end:], m)
		if j < 0 {
			return false
		}
		i = end + j
	}
	return false
}

// deliveryReport 는 전달 보고의 본문이다(api 의 deliveryRequest).
type deliveryReport struct {
	SessionID string `json:"session_id"`
	SessionCC string `json:"session_cc"`
	Receipt   string `json:"receipt,omitempty"`
}

// reportDeliveries 는 대화 폴더 d 의 출력 시도 기록을 원장에 보고한다: 보고 안 한 출력 시도마다 emitted(요청마다 따로 멱등 키), 그다음
// 대화 기록에 표지가 보이면 received(receipt transcript). 끝난 줄(받음 · 닫힘 · 덮임)이면 그 기록을 지운다. 전달 보고의 403 은 **그 기록만**
// 지운다(dropRefusedEmit) - 대화의 전달을 끄지 않는다: /clear 뒤 resume 으로 다른 세션 행에서 사는 대화의 옛 기록(지난 세션)이 403 을 받아도
// 그 대화의 다음 UPS 는 보드 답을 싣고 기록을 지금 세션으로 다시 적는다. 404 는 시도 · 나이 상한(refuseEmit), 라우트 없는 404(no_route)와
// 미도달 · 5xx 는 기록을 그대로 두고 다음 자식이 잇는다.
//
// 대화 전체를 끄는 표지(deliveries.off)는 두지 않는다. 토큰 · 기기 전체 거절(공용 토큰 - asks 의 for_cc refused no_device)이면 notices 가
// 보드 답을 아예 안 내므로 출력 시도 기록이 생기지 않는다 - 끌 것이 없다.
func (s *settler) reportDeliveries(ctx context.Context, d *privDir) {
	names, err := d.names()
	if err != nil {
		return
	}
	for _, n := range names {
		id, ok := strings.CutSuffix(n, ".emit")
		if !s.deliveryOn() || ctx.Err() != nil {
			return // 라우트 없는 404 뒤(dropDeliveryCaps) · 기한
		}
		if !ok || !deliveryIDShape(id) {
			continue
		}
		s.reportDelivery(ctx, d, id)
	}
}

// reportDelivery 는 출력 시도 기록 하나를 보고한다(reportDeliveries). 실은 실행과 서버 · 토큰 지문이 다르면 보내지 않는다(그 지문의 실행이
// 잇는다). 수명(emitExpired)을 넘은 기록은 보내지 않고 지운다. 받은 403 · 404 는 보내는 대화와 무관하게 같은 판정이다(지문이 같으면 보내는
// 바이트가 같다 - dropRefusedEmit · refuseEmit). 바뀐 것이 없으면 기록을 다시 쓰지 않는다(updateEmit). 실제로 전달 보고를 보냈으면 참이다
// (훑기의 전달 보고 상한에 든다).
func (s *settler) reportDelivery(ctx context.Context, d *privDir, id string) (sent bool) {
	var e emitRecord
	if err := readTurnJSON(d, id+".emit", &e); err != nil || e.Session == "" || e.SessionCC == "" || e.Endpoint != s.endpoint {
		return false
	}
	if emitExpired(e, s.now()) {
		_ = d.remove(id + ".emit")
		return false
	}
	body := deliveryReport{SessionID: e.Session, SessionCC: e.SessionCC}
	tag := deliveryKeyTag(e.Session, e.SessionCC)
	reported := slices.Clone(e.Reported)
	for _, seq := range e.Seqs {
		if slices.Contains(reported, seq) {
			continue
		}
		res, code := s.postDelivery(ctx, id, "emitted", "fd-emit-"+id+"-"+seq+"-"+tag, body)
		sent = true
		switch code {
		case deliveryDone:
			_ = d.remove(id + ".emit")
			return
		case deliveryRetry:
			_ = s.updateEmit(d, id, reported, 0, 0)
			return
		case deliveryForbidden:
			s.dropRefusedEmit(d, id, e)
			return
		case deliveryRefused:
			s.refuseEmit(d, id, e, reported)
			return
		}
		reported = append(reported, seq)
		if res != nil && !judge.DeliveryOpen(res.Delivery.State) {
			_ = d.remove(id + ".emit")
			return
		}
	}
	if err := s.updateEmit(d, id, reported, 0, 0); err != nil || e.Transcript == "" {
		return
	}
	found, next, err := findDeliveryMarkers(ctx, e.Transcript, max(e.From, e.Cursor), []string{id})
	if err != nil {
		return
	}
	if !found[id] {
		_ = s.updateEmit(d, id, reported, next, 0)
		return
	}
	body.Receipt = judge.ReceiptTranscript
	_, code := s.postDelivery(ctx, id, "received", "fd-recv-"+id+"-"+tag, body)
	switch code {
	case deliveryRetry:
	case deliveryForbidden:
		s.dropRefusedEmit(d, id, e)
	case deliveryRefused:
		s.refuseEmit(d, id, e, reported)
	default:
		_ = d.remove(id + ".emit")
	}
	return true
}

// dropRefusedEmit 은 403(대화 증명이 안 섬)을 받은 출력 시도 기록 e 를 지운다 - 폴더 잠금 아래 다시 읽어 보고한 대화(Session · SessionCC)가
// 그대로일 때만이다. 그사이 그 대화의 UPS 가 기록을 지금 세션으로 고쳐 썼으면(/clear 뒤 resume) 그 기록은 새 대화의 몫이라 남긴다. 지운 줄이
// 아직 열려 있으면 그 대화의 다음 UPS 가 다시 싣고 새로 적는다.
func (s *settler) dropRefusedEmit(d *privDir, id string, e emitRecord) {
	_ = withDirLock(d, turnLockWait, func() error {
		var now emitRecord
		if err := readTurnJSON(d, id+".emit", &now); err != nil || now.Session != e.Session || now.SessionCC != e.SessionCC {
			return nil
		}
		return d.remove(id + ".emit")
	})
}

// refuseEmit 은 출력 시도 기록 e 가 받은 404 하나를 센다: 상한 emitRefuseMax 에 닿았거나 처음 실은 접수 뒤 settleRetryAge 가 지났으면
// 기록을 지우고, 아니면 거절 수를 더해 적는다(다음 보고가 다시 해 본다 - 증명이 잠깐 안 선 대화).
func (s *settler) refuseEmit(d *privDir, id string, e emitRecord, reported []string) {
	born, ok := emitBorn(e)
	if e.Refused+1 >= emitRefuseMax || !ok || s.now().Sub(born) > settleRetryAge {
		_ = d.remove(id + ".emit")
		return
	}
	_ = s.updateEmit(d, id, reported, 0, 1)
}

// deliveryKeyTag 는 전달 보고 멱등 키의 대화 몫이다(보고하는 (session, session_cc) 의 지문 앞 8자). 키는 본문과 짝이다 - 같은 줄을 /clear ·
// 재개로 바뀐 대화가 보고하면 본문(session_cc)이 달라지므로 키도 달라야 서버의 같은 키 · 다른 요청 거절(idempotency_conflict)에 안 걸린다.
func deliveryKeyTag(session, cc string) string {
	sum := sha256.Sum256([]byte(strconv.Itoa(len(session)) + ":" + session + "\x00" + cc))
	return hex.EncodeToString(sum[:])[:8]
}

// updateEmit 는 보고한 출력 시도 번호 · 표지 찾기 커서(cursor - 앞으로만 옮긴다) · 거절 수(refused 만큼 더한다)를 폴더 잠금 아래 기록에
// 옮긴다(그사이 UPS 가 더한 번호를 잃지 않게 다시 읽는다). 바뀐 것이 없으면 쓰지 않는다 - 되풀이 보고가 기록과 대화 폴더의 수정 시각을
// 새로 하면 잠잠한 대화 폴더의 가지치기(pruneIdle)가 영영 그 폴더를 건너뛴다.
func (s *settler) updateEmit(d *privDir, id string, reported []string, cursor int64, refused int) error {
	return withDirLock(d, turnLockWait, func() error {
		var e emitRecord
		if err := readTurnJSON(d, id+".emit", &e); err != nil {
			return err
		}
		if slices.Equal(e.Reported, reported) && cursor <= e.Cursor && refused == 0 {
			return nil
		}
		e.Reported = reported
		e.Cursor = max(e.Cursor, cursor)
		e.Refused += refused
		return writeTurnJSON(d, id+".emit", e)
	})
}

// 전달 보고 한 번의 갈래다.
const (
	deliveryOK        = iota // 받았다(응답의 상태를 본다)
	deliveryDone             // 그 줄은 끝났다(덮임 409) - 기록을 지운다
	deliveryRetry            // 결과 모름(미도달 · 5xx · 모르는 응답 · 같은 키의 다른 요청 · 라우트 없는 404) - 기록을 둔다
	deliveryRefused          // 404(그 대화에 없는 줄) - 시도 · 나이 상한 안이면 기록을 둔다(refuseEmit)
	deliveryForbidden        // 403(보고한 대화의 증명이 안 섬) - 그 기록만 지운다(dropRefusedEmit)
)

// postDelivery 는 전달 보고 하나를 보낸다(멱등 키 key). 403 · 404 는 보내는 실행이 그 대화의 자식이든 남의 대화의 훑기든 같은 판정이다 -
// 실은 실행과 서버 · 토큰 지문이 같아야 보내므로(reportDelivery) 주체 · 본문이 같은 요청이다. 라우트가 없다는 404(no_route · 코드 없는
// 평문 404 - 그 줄이 없다는 것이 아니다)는 결과 모름이고, 능력 표지 캐시를 버리고 이번 실행의 전달 보고를 끈다(dropDeliveryCaps).
func (s *settler) postDelivery(ctx context.Context, id, what, key string, body deliveryReport) (*service.DeliveryResult, int) {
	raw, _, err := s.a.cli.doWith(ctx, http.MethodPost, "/api/v1/deliveries/"+urlPath(id)+"/"+what, body, key, s.reporter())
	if err == nil {
		var res service.DeliveryResult
		if json.Unmarshal(raw, &res) != nil {
			return nil, deliveryRetry
		}
		return &res, deliveryOK
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		return nil, deliveryRetry
	}
	switch {
	case ae.Status == http.StatusForbidden:
		return nil, deliveryForbidden
	case ae.Status == http.StatusNotFound && (ae.Code == judge.NoRouteCode || ae.Code == ""):
		s.dropDeliveryCaps()
		return nil, deliveryRetry
	case ae.Status == http.StatusNotFound:
		return nil, deliveryRefused
	case ae.Status == http.StatusConflict && ae.Code == service.CodeIdempotencyConflict:
		return nil, deliveryRetry // 같은 키에 다른 본문이 먼저 섰다 - 써졌는지 모른다
	case ae.Status == http.StatusConflict:
		return nil, deliveryDone
	}
	return nil, deliveryRetry
}

// dropDeliveryCaps 는 전달 보고 경로가 없다는 서버(옛 판으로 내림 · 앞단 경로 어긋남)를 본 뒤의 몫이다: 이번 실행은 더 보고하지 않고(같은
// 훑기에서 남은 줄을 되풀이해 보내지 않는다), 캐시된 능력 표지(caps.json)를 지워 다음 UPS · 자식이 /healthz 를 다시 읽게 한다.
func (s *settler) dropDeliveryCaps() {
	s.caps.Deliveries = false
	if root, err := turnRoot(s.state, s.server); err == nil {
		_ = root.remove("caps.json")
		root.close()
	}
}
