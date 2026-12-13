package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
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
// 표지를 찾을 대화 기록과 처음 실은 때의 크기(그 앞에는 표지가 있을 수 없다), Session · SessionCC 는 보고할 대화다.
type emitRecord struct {
	V          int      `json:"v"`
	ID         string   `json:"id"`
	Project    string   `json:"project"`
	Item       string   `json:"item"`
	Session    string   `json:"session"`
	SessionCC  string   `json:"session_cc"`
	Transcript string   `json:"transcript,omitempty"`
	From       int64    `json:"from"`
	Seqs       []string `json:"seqs"`
	Reported   []string `json:"reported,omitempty"`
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
			e.Session, e.SessionCC = en.Session, en.SessionCC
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
// 열기 뒤 같은 파일인지 다시 잰다 - FIFO · 장치면 자식이 멈춘다), 읽는 동안 ctx 를 본다.
func findDeliveryMarkers(ctx context.Context, path string, from int64, ids []string) (map[string]bool, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !lfi.Mode().IsRegular() {
		return nil, errors.New("대화 기록이 정규 파일이 아니다")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|nonblockOpenFlag, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		return nil, errors.New("대화 기록이 잰 뒤 바뀌었다")
	}
	if from > 0 {
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			return nil, err
		}
	}
	found := map[string]bool{}
	sc := bufio.NewScanner(io.LimitReader(f, markerScanMax))
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := sc.Bytes()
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
	return found, sc.Err()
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
// 대화 기록에 표지가 보이면 received(receipt transcript). 끝난 줄(받음 · 닫힘 · 덮임 · 없음)이면 그 기록을 지운다. 전달 보고(POST)의
// 403 이면 그 대화의 전달을 turnOffTTL 동안 끈다(deliveries.off). 미도달 · 5xx 는 기록을 그대로 두고 다음 자식이 잇는다.
func (s *settler) reportDeliveries(ctx context.Context, d *privDir) {
	names, err := d.names()
	if err != nil {
		return
	}
	for _, n := range names {
		id, ok := strings.CutSuffix(n, ".emit")
		if !ok || !deliveryIDShape(id) || ctx.Err() != nil {
			continue
		}
		s.reportDelivery(ctx, d, id)
	}
}

func (s *settler) reportDelivery(ctx context.Context, d *privDir, id string) {
	var e emitRecord
	if err := readTurnJSON(d, id+".emit", &e); err != nil || e.Session == "" || e.SessionCC == "" {
		return
	}
	body := deliveryReport{SessionID: e.Session, SessionCC: e.SessionCC}
	for _, seq := range e.Seqs {
		if slices.Contains(e.Reported, seq) {
			continue
		}
		res, code := s.postDelivery(ctx, d, id, "emitted", "fd-emit-"+id+"-"+seq, body)
		switch code {
		case deliveryDone:
			_ = d.remove(id + ".emit")
			return
		case deliveryRetry:
			return
		}
		e.Reported = append(e.Reported, seq)
		if res != nil && !judge.DeliveryOpen(res.Delivery.State) {
			_ = d.remove(id + ".emit")
			return
		}
	}
	if err := s.updateEmit(d, id, e.Reported); err != nil {
		return
	}
	if e.Transcript == "" {
		return
	}
	found, err := findDeliveryMarkers(ctx, e.Transcript, e.From, []string{id})
	if err != nil || !found[id] {
		return
	}
	body.Receipt = judge.ReceiptTranscript
	if _, code := s.postDelivery(ctx, d, id, "received", "fd-recv-"+id, body); code != deliveryRetry {
		_ = d.remove(id + ".emit")
	}
}

// updateEmit 는 보고한 출력 시도 번호를 폴더 잠금 아래 기록에 옮긴다(그사이 UPS 가 더한 번호를 잃지 않게 다시 읽는다).
func (s *settler) updateEmit(d *privDir, id string, reported []string) error {
	return withDirLock(d, turnLockWait, func() error {
		var e emitRecord
		if err := readTurnJSON(d, id+".emit", &e); err != nil {
			return err
		}
		e.Reported = reported
		return writeTurnJSON(d, id+".emit", e)
	})
}

// 전달 보고 한 번의 갈래다.
const (
	deliveryOK    = iota // 받았다(응답의 상태를 본다)
	deliveryDone         // 그 줄은 끝났다(덮임 409 · 없음 404 · 403 끔) - 기록을 지운다
	deliveryRetry        // 결과 모름(미도달 · 5xx · 모르는 응답) - 기록을 둔다
)

// postDelivery 는 전달 보고 하나를 보낸다(멱등 키 key).
func (s *settler) postDelivery(ctx context.Context, d *privDir, id, what, key string, body deliveryReport) (*service.DeliveryResult, int) {
	raw, _, err := s.a.cli.do(ctx, http.MethodPost, "/api/v1/deliveries/"+urlPath(id)+"/"+what, body, key)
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
	switch ae.Status {
	case http.StatusForbidden:
		_ = setTurnOff(d, "deliveries", "403 "+diagCode(ae.Code), s.now())
		return nil, deliveryDone
	case http.StatusNotFound, http.StatusConflict:
		return nil, deliveryDone
	}
	return nil, deliveryRetry
}
