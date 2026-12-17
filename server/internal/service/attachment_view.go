package service

import (
	"context"

	"github.com/kweiza/flightdeck/internal/attachname"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 보드의 첨부 보기 재료(스펙 4.7 카드 상세 「첨부」 · 4.6.2). 줄 갈래는 board.MediaOf 하나이고, 여기서는 att 줄을 **그 대상의 참조 행**과
// 맞대 바이트를 부를 수 있는 줄(att)과 못 부르는 줄(unreferenced)을 가른다. 권한은 아니다 - 바이트는 늘 GET /att 가 다시 판정한다.

// MediaUnreferenced 는 att 줄인데 그 대상(카드 본문 · 판단)의 참조 행이 없거나 첨부 행이 없는 것이다(「참조할 수 없는 첨부」). 이름이
// 숨김 · 비밀 꼴이라 서버가 참조로 안 잇는 줄(attachname.DeniedName - store.RefDeniedName)도 이것이고, 그때 Text 가 그 고정 사유다.
const MediaUnreferenced = "unreferenced"

// MediaUnchecked 는 att 줄인데 참조 대조를 못 읽어 부를 수 있는지 모르는 것이다(「확인 못 한 첨부」 - 실패 한 줄 attachments 와 함께).
const MediaUnchecked = "unchecked"

// axisAttachments 는 첨부 참조 대조의 파생 축이다(못 읽으면 att 줄이 「확인 못 함」 - 「첨부 없음」 · 「참조할 수 없음」이 아니다).
const axisAttachments = "attachments"

// KanbanThumbsMax 는 칸반 카드 하나에 싣는 그림 썸네일의 최대 수다(옛 Python 보드와 같다).
const KanbanThumbsMax = 3

// KanbanMedia 는 보드가 그릴 첨부 줄 하나다. att 면 Class · Mime · Size 가 저장된 바이트의 것이다.
type KanbanMedia struct {
	board.Media
	Class blob.Class `json:"class,omitempty"`
	Mime  string     `json:"mime,omitempty"`
	Size  int64      `json:"size,omitempty"`
}

// mediaRefs 는 대상마다 참조한 sha → 참조 행이다.
type mediaRefs struct {
	items     map[string]map[string]store.AttachmentRefRow
	judgments map[string]map[string]store.AttachmentRefRow
}

// item · judgment 는 그 대상의 참조 표다(MediaFor 의 refs). 대조를 읽었으면(ok) 참조가 없어도 빈 표이고, 못 읽었으면 nil(「확인 못 함」)이다.
func (m mediaRefs) item(id string, ok bool) map[string]store.AttachmentRefRow {
	return refsOf(m.items, id, ok)
}

func (m mediaRefs) judgment(id string, ok bool) map[string]store.AttachmentRefRow {
	return refsOf(m.judgments, id, ok)
}

func refsOf(at map[string]map[string]store.AttachmentRefRow, id string, ok bool) map[string]store.AttachmentRefRow {
	if !ok {
		return nil
	}
	if r := at[id]; r != nil {
		return r
	}
	return map[string]store.AttachmentRefRow{}
}

func indexMediaRefs(rows []store.AttachmentRefRow) mediaRefs {
	m := mediaRefs{items: map[string]map[string]store.AttachmentRefRow{}, judgments: map[string]map[string]store.AttachmentRefRow{}}
	for _, r := range rows {
		at, key := m.items, r.ItemID
		if r.JudgmentID != "" {
			at, key = m.judgments, r.JudgmentID
		}
		if at[key] == nil {
			at[key] = map[string]store.AttachmentRefRow{}
		}
		at[key][r.SHA] = r
	}
	return m
}

// MediaFor 는 본문 body 의 첨부 줄을 그 대상의 참조(refs - 그 대상이 참조한 sha → 행)와 맞댄 꼴이다. 순수 함수다. 늘 빈 목록이지 null 이
// 아니다. refs 가 nil 이면 참조 대조를 못 읽은 것이다 - att 줄만 MediaUnchecked(「확인 못 함」)이고 나머지 줄(못 올림 · 경로 · 주소 · 글)은
// 그대로 그린다: 첨부 줄은 본문 나머지에서 이미 빠지므로 목록째 비우면 그 줄이 화면 어디에도 없다.
func MediaFor(body string, refs map[string]store.AttachmentRefRow) []KanbanMedia {
	ms := board.MediaOf(body)
	out := make([]KanbanMedia, 0, len(ms))
	for _, m := range ms {
		km := KanbanMedia{Media: m}
		if m.State == board.MediaAtt {
			switch r, ok := refs[m.SHA]; {
			case attachname.DeniedBase(m.Name) != "": // 서버 참조 채우기와 같은 줄 판정 - 같은 sha 의 다른 줄이 참조여도 이 줄은 아니다
				km.State, km.Text = MediaUnreferenced, attachname.DeniedBase(m.Name)
			case refs == nil:
				km.State = MediaUnchecked
			case ok && r.Stored:
				km.Class, km.Mime, km.Size = blob.ClassOf(r.Mime), r.Mime, r.Size
			default:
				km.State = MediaUnreferenced
			}
		}
		out = append(out, km)
	}
	return out
}

// hasAtt 는 본문에 att 줄이 있는가다(없으면 참조 대조 질의를 안 한다).
func hasAtt(body string) bool {
	for _, m := range board.MediaOf(body) {
		if m.State == board.MediaAtt {
			return true
		}
	}
	return false
}

// itemMedia 는 카드 상세의 첨부 재료다: 카드 본문 · 판단마다. att 줄이 없으면 질의 없이 빈 대조로 짓는다. 못 읽으면 ok 거짓과 실패 한 줄이다.
func (s *Service) itemMedia(ctx context.Context, project string, it model.Item, js []model.Judgment, d *derive) (mediaRefs, bool) {
	var jids []string
	need := hasAtt(it.Body)
	for _, j := range js {
		if hasAtt(j.Body) {
			jids = append(jids, j.ID)
		}
	}
	if !need && len(jids) == 0 {
		return indexMediaRefs(nil), true
	}
	var items []string
	if need {
		items = []string{it.ID}
	}
	rows, err := s.st.AttachmentsOf(ctx, project, items, jids)
	if err != nil {
		s.failQuery(ctx, d, axisAttachments, err)
		return mediaRefs{}, false
	}
	return indexMediaRefs(rows), true
}

// kanbanThumbs 는 칸반 카드마다 썸네일(본문 그림 줄 가운데 그 카드의 참조가 있고 저장된 바이트가 그림인 것, 앞 KanbanThumbsMax 개)을 채운다.
// 못 읽으면 썸네일 칸이 null 로 남고 실패 한 줄이다.
func (s *Service) kanbanThumbs(ctx context.Context, project string, cards []KanbanCard, d *derive) {
	var ids []string
	for _, c := range cards {
		for _, v := range c.Images {
			if board.MediaValue("그림", v).State == board.MediaAtt {
				ids = append(ids, c.ID)
				break
			}
		}
	}
	if len(ids) == 0 {
		return
	}
	rows, err := s.st.AttachmentsOf(ctx, project, ids, nil)
	if err != nil {
		s.failQuery(ctx, d, axisAttachments, err)
		return
	}
	refs := indexMediaRefs(rows)
	for i := range cards {
		var thumbs []KanbanMedia
		for _, v := range cards[i].Images {
			if len(thumbs) == KanbanThumbsMax {
				break
			}
			m := board.MediaValue("그림", v)
			if m.State != board.MediaAtt {
				continue
			}
			r, ok := refs.items[cards[i].ID][m.SHA]
			if !ok || !r.Stored || blob.ClassOf(r.Mime) != blob.ClassImage {
				continue
			}
			thumbs = append(thumbs, KanbanMedia{Media: m, Class: blob.ClassImage, Mime: r.Mime, Size: r.Size})
		}
		cards[i].Thumbs = thumbs
	}
}

// LegacyItem 은 이관 전 로컬 경로 줄이 남은 열린 · 선점된 항목 하나다(fd attach --backfill 의 대상). BodySHA256 은 이 본문의
// store.BodyDigest 다 - 고칠 때 조건부 개정(expected_body_sha256)으로 그대로 보낸다. Writers 는 이 본문을 쓴 주체들(만든 쓰기 · 본문을 바꾼
// 개정)이다 - 클라이언트가 자기(whoami)와 맞대 남이 쓴 본문의 경로로 자기 기기 파일을 올리지 않게 한다.
type LegacyItem struct {
	ID         string          `json:"id"`
	State      model.ItemState `json:"state"`
	Title      string          `json:"title"`
	Body       string          `json:"body"`
	BodySHA256 string          `json:"body_sha256"`
	Writers    []BodyWriter    `json:"writers"`
}

// BodyWriter 는 본문을 쓴 주체 하나다(store.BodyWriter). Account 가 비면 계정을 모르는 쓰기, Machine 이 비면 세션 없이 쓴 것(기기를 모른다)이다.
type BodyWriter struct {
	Account string `json:"account"`
	Login   string `json:"login,omitempty"`
	Machine string `json:"machine,omitempty"`
}

// LegacyItems 는 GET /api/v1/attachments/legacy/items 의 응답 한 쪽이다. Next 가 비지 않으면 다음 쪽이 있다(after=Next 로 이어 읽는다).
type LegacyItems struct {
	Project string       `json:"project"`
	Items   []LegacyItem `json:"items"`
	Next    string       `json:"next,omitempty"`
}

// legacyPageBytes 는 legacy 목록 한 쪽의 본문 · 제목 바이트 상한이다(넘는 항목에서 쪽을 끊는다 - 한 항목은 늘 싣는다). 클라이언트의 응답
// 읽기 상한(16 MiB)보다 넉넉히 작다. legacyScan 은 원장에서 한 번에 읽는 항목 수다.
const (
	legacyPageBytes = 4 << 20
	legacyScan      = 200
)

// LegacyAttachmentItems 는 그 프로젝트의 열린 · 선점된 항목 가운데 본문에 이관 전 로컬 경로 줄(board.MediaLegacy)이 있는 것의 한 쪽이다
// (id 순, after 뒤부터 - 안정 커서). 닫힌 항목 · 판단은 안 낸다(backfill 이 고치지 않는다). 없는 프로젝트는 404 다(빈 목록으로 접지 않는다 -
// 이름 오타가 「고칠 것 0개」로 끝나지 않게). 읽기다 - 세션 · 항목 · 이벤트를 쓰지 않는다.
func (s *Service) LegacyAttachmentItems(ctx context.Context, project, after string) (LegacyItems, error) {
	p, err := s.GateTargetProject(ctx, "", project)
	if err != nil {
		return LegacyItems{}, err
	}
	if _, err := s.st.GetProject(ctx, p); err != nil {
		return LegacyItems{}, err
	}
	out := LegacyItems{Project: p, Items: []LegacyItem{}}
	size, cursor := 0, after
scan:
	for {
		its, err := s.st.ActiveItemsAfter(ctx, p, cursor, legacyScan)
		if err != nil {
			return LegacyItems{}, err
		}
		for _, it := range its {
			cursor = it.ID
			if !board.HasLegacyMedia(it.Body) {
				continue
			}
			out.Items = append(out.Items, LegacyItem{ID: it.ID, State: it.State, Title: it.Title, Body: it.Body,
				BodySHA256: store.BodyDigest(it.Body), Writers: []BodyWriter{}})
			if size += len(it.Body) + len(it.Title); size >= legacyPageBytes {
				out.Next = cursor
				break scan
			}
		}
		if len(its) < legacyScan {
			break
		}
	}
	if len(out.Items) == 0 {
		return out, nil
	}
	ids := make([]string, len(out.Items))
	at := map[string]int{}
	for i, it := range out.Items {
		ids[i], at[it.ID] = it.ID, i
	}
	ws, err := s.st.BodyWriters(ctx, p, ids)
	if err != nil {
		return LegacyItems{}, err
	}
	for _, w := range ws {
		if i, ok := at[w.ItemID]; ok {
			out.Items[i].Writers = append(out.Items[i].Writers, BodyWriter{Account: w.Account, Login: w.Login, Machine: w.Machine})
		}
	}
	return out, nil
}
