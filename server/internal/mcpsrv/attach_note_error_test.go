package mcpsrv

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// attachNoteFailBackend 는 첨부 바꾸기 뒤 쓰기가 실패하는 백엔드다: Note 가 첨부 결과 줄을 쌓고 오류를 낸다(cmd/fd 의 REST 백엔드가
// 업로드를 마친 뒤 POST 가 거절된 꼴).
type attachNoteFailBackend struct {
	noteSpyBackend
	pending string
}

func (b *attachNoteFailBackend) Note(context.Context, service.NoteInput) (service.NoteResult, error) {
	b.called = true
	b.pending = "첨부: 그림 a.png 올림"
	return service.NoteResult{}, errors.New("서버가 쓰기를 거절했다")
}

func (b *attachNoteFailBackend) AttachNote() string {
	n := b.pending
	b.pending = ""
	return n
}

func (b *attachNoteFailBackend) BeatAs(context.Context, string, string, model.SignalKind, []string) error {
	return nil
}

// 꼬리를 안 붙이고 끝난 오류 갈래의 첨부 결과는 그 응답에 실린다 - 남기면 다음 무관한 도구 응답에 붙는다(m7).
func TestAttachNoteLeavesWithTheFailedWrite(t *testing.T) {
	be := &attachNoteFailBackend{}
	s := gatedServer(be)
	res := s.callTool(context.Background(), "note", json.RawMessage(`{"kind":"ask","body":"본문","item_id":"x"}`))
	if !be.called || !res.IsError {
		t.Fatalf("쓰기 실패 갈래가 아니다: called=%v\n%s", be.called, resText(res))
	}
	if !strings.Contains(resText(res), "그림 a.png 올림") {
		t.Fatalf("실패한 쓰기의 첨부 결과가 그 응답에 없다:\n%s", resText(res))
	}
	if be.pending != "" {
		t.Fatalf("첨부 결과가 다음 응답 몫으로 남았다: %q", be.pending)
	}
}
