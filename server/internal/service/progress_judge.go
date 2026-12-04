package service

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 진행 화면(서버 보드)이 싣는 판정 셋 - 디스크 임계 · 스냅숏 낡음 · 탈락 사유 분포. 옛 대시보드(web)가 렌더 안에서 하던 판정을 서비스로
// 옮겼다: 화면은 판정을 짓지 않고 서버가 정한 값을 그린다. 셋 다 순수 함수다.

// ResourceAlert 는 자원 한 축의 상태다. Text 는 늘 채운다.
type ResourceAlert struct {
	Level string `json:"level"` // ok | warn | crit | unknown
	Text  string `json:"text"`
}

// JudgeDisk 는 디스크 여유를 판정한다. 순수 함수다.
//
// ★ known=false 를 0% 로 접지 않는다. 0% 는 "가득 찼다"는 값이고 "못 쟀다"는 값이 아니다. 뭉개면 못 재는 플랫폼에서 상시 빨간불이
// 되고, 상시 점등된 경고는 판별력이 0이다.
func JudgeDisk(known bool, freePct float64) ResourceAlert {
	if !known {
		return ResourceAlert{"unknown", "디스크 여유를 못 쟀다 — 이 축은 지금 관측되지 않는다"}
	}
	pct := fmt.Sprintf("%.1f%%", freePct)
	switch {
	case freePct < 5:
		return ResourceAlert{"crit", "디스크 여유 " + pct + " — 임계(5%) 아래다"}
	case freePct < 15:
		return ResourceAlert{"warn", "디스크 여유 " + pct + " — 주의(15%) 아래다"}
	default:
		return ResourceAlert{"ok", "디스크 여유 " + pct}
	}
}

// SnapshotState 는 스냅숏 수치를 지금 믿어도 되는지다.
type SnapshotState string

const (
	SnapshotCurrent SnapshotState = "current" // 판정 당시 입력이 지금 입력과 같다
	SnapshotStale   SnapshotState = "stale"   // 다르다 — 이 숫자는 낡았다
	SnapshotUnknown SnapshotState = "unknown" // 대조할 축이 없다. **현재라고 읽히면 안 된다**
)

// SnapshotVerdict 는 낡음 판정이다. 불리언이 아니라 **사유**를 담는다.
type SnapshotVerdict struct {
	State  SnapshotState `json:"state"`
	Reason string        `json:"reason"` // 늘 채운다
}

// JudgeSnapshot 은 보관된 input_digest 를 현재 입력과 대조한다. 순수 함수다.
//
// ★ 세 값을 가른다. 불리언으로 접으면 "대조해 보니 같다"와 "대조할 것이 없다"가 같은 초록이 되고, 근거 없는 숫자가 가장 믿음직하게
// 보인다. 비교는 공백을 걷어낸 **정확 일치**다 - 접두 일치(짧은 sha)를 같다고 보지 않는다.
func JudgeSnapshot(inputDigest, currentDigest string) SnapshotVerdict {
	in, cur := strings.TrimSpace(inputDigest), strings.TrimSpace(currentDigest)
	switch {
	case in == "" && cur == "":
		return SnapshotVerdict{SnapshotUnknown, "판정 당시 입력 해시도 현재 입력도 없다 — 이 숫자가 지금 것인지 말할 수 없다"}
	case in == "":
		return SnapshotVerdict{SnapshotUnknown, "판정 당시 입력 해시가 비어 있다 — 대조할 축이 없다"}
	case cur == "":
		return SnapshotVerdict{SnapshotUnknown, "현재 입력을 못 읽었다(기본 브랜치 ref 관측 없음) — 대조할 축이 없다"}
	case in == cur:
		return SnapshotVerdict{SnapshotCurrent, "판정 당시 입력이 현재 입력과 같다(" + shortSHA(cur) + ")"}
	default:
		return SnapshotVerdict{SnapshotStale, "이 숫자는 낡았다 — 판정 당시 입력 " + shortSHA(in) + ", 현재 입력 " + shortSHA(cur)}
	}
}

// ReasonCount 는 탈락 사유 하나의 집계다.
type ReasonCount struct {
	Reason  string   `json:"reason"`
	Count   int      `json:"count"`
	Items   []string `json:"items"`   // 예시(최대 3건). 사유만 있고 대상이 없으면 되짚을 수가 없다
	Example string   `json:"example"` // 그 사유의 상세 한 줄
}

// RejectionStats 는 분포 한 벌이다.
type RejectionStats struct {
	Evals   int           `json:"evals"`   // 판정 회수
	Picked  int           `json:"picked"`  // 그중 추천이 나온 회수
	None    int           `json:"none"`    // 적격 0건이었던 회수
	Total   int           `json:"total"`   // 탈락 줄 수(not-top 제외)
	NotTop  int           `json:"not_top"` // 적격이었으나 추천 순위 밖 — **거르는 축이 아니다**
	Reasons []ReasonCount `json:"reasons"`
	Since   time.Time     `json:"since"`
	Until   time.Time     `json:"until"`
}

// RejectionDistribution 은 pick_eval 기록에서 사유 분포를 만든다. 순수 함수다.
//
// 정렬은 건수 내림차순, 같으면 사유 이름 오름차순이다. ★ judge.RejectNotTop 은 분포에서 뺀다 - 거르는 축이 아니라 「적격이었으나 추천
// 1건에 못 들었다」는 원장 완결용 줄이라, 섞어 세면 가장 흔한 코드가 늘 그것이 되어 분포가 아무것도 말하지 못한다(NotTop 으로 따로).
func RejectionDistribution(evals []model.PickEval) RejectionStats {
	st := RejectionStats{Evals: len(evals)}
	idx := map[string]*ReasonCount{}
	for _, e := range evals {
		if e.Picked != "" {
			st.Picked++
		} else {
			st.None++
		}
		if !e.At.IsZero() {
			if st.Since.IsZero() || e.At.Before(st.Since) {
				st.Since = e.At
			}
			if e.At.After(st.Until) {
				st.Until = e.At
			}
		}
		for _, r := range e.Rejected {
			code := strings.TrimSpace(r.Reason)
			if code == judge.RejectNotTop {
				st.NotTop++
				continue
			}
			st.Total++
			if code == "" {
				// 사유 코드가 빈 줄은 버리지 않고 이름을 붙여 센다 - 버리면 「사유를 안 남긴 판정」이 통계에서 사라진다.
				code = "(사유 코드 없음)"
			}
			rc, ok := idx[code]
			if !ok {
				rc = &ReasonCount{Reason: code, Items: []string{}}
				idx[code] = rc
			}
			rc.Count++
			if r.Item != "" && len(rc.Items) < 3 {
				rc.Items = append(rc.Items, r.Item)
			}
			if rc.Example == "" {
				rc.Example = r.Detail
			}
		}
	}
	st.Reasons = make([]ReasonCount, 0, len(idx))
	for _, rc := range idx {
		st.Reasons = append(st.Reasons, *rc)
	}
	sort.Slice(st.Reasons, func(i, j int) bool {
		if st.Reasons[i].Count != st.Reasons[j].Count {
			return st.Reasons[i].Count > st.Reasons[j].Count
		}
		return st.Reasons[i].Reason < st.Reasons[j].Reason
	})
	return st
}
