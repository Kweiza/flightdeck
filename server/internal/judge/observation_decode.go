package judge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/nulesc"
)

// 관측 본문의 엄격 해석. 서버의 끝점(api 의 readObservation)과 기기의 송신 인코더(observe)가 이 한 함수를 쓴다 - 기기는 보낼 **최종
// 바이트**를 서버와 같은 해석 · 꼴 검사(CheckObservation)로 잰 뒤 그 바이트를 그대로 보낸다. 해석 규칙이 두 벌이면 기기에서 지난 본문이
// 서버에서 400 이 된다.

// ObsDecodeError 는 해석 거절이다 - 코드 · 문구 · 처방. 끝점이 400 으로 옮긴다(문구에 본문 원문을 안 싣는다).
type ObsDecodeError struct {
	Code, Message, Guidance string
}

func (e *ObsDecodeError) Error() string { return e.Code + ": " + e.Message }

func obsDecodeBad(code, msg, guidance string) *ObsDecodeError {
	return &ObsDecodeError{Code: code, Message: msg, Guidance: guidance}
}

// DecodeObservation 은 관측 본문을 엄격히 푼다. 순수 함수다: JSON 객체 하나(첫 글자가 `{`), 모든 배열 · 객체의 원소 수가 상한 안
// (ScanObservation - 풀기 **전에** 토큰 단위로 재어 원소를 담지 않는다), 모르는 칸 거절(중첩 포함 - model.Field 가 같은 규칙으로 푼다),
// 객체 뒤에는 공백만, 그리고 입력 글 규칙(nulesc.Input - 다른 쓰기의 입력 검사와 같은 함수). 거절은 *ObsDecodeError 이거나 nulesc 의
// *Refusal 이다.
func DecodeObservation(body []byte) (model.ObservationPut, error) {
	var dst model.ObservationPut
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 {
		return dst, obsDecodeBad("empty_body", "요청 본문이 비었다", "JSON 객체 하나를 실어라.")
	}
	if trimmed[0] != '{' {
		return dst, obsDecodeBad("bad_json", "관측 본문은 JSON 객체 하나여야 한다", "")
	}
	if _, err := ScanObservation(body); err != nil {
		return dst, err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&dst); err != nil {
		return dst, obsDecodeBad("bad_json", "관측 본문을 읽을 수 없다(모르는 칸 · 타입 틀림 포함)", "칸 이름과 타입을 확인해라.")
	}
	if len(bytes.TrimLeft(body[dec.InputOffset():], " \t\r\n")) > 0 {
		return dst, obsDecodeBad("trailing_data", "관측 객체 뒤에 다른 글이 붙었다", "JSON 객체 하나만 싣는다.")
	}
	if err := nulesc.Input(body, &dst); err != nil {
		return dst, err
	}
	return dst, nil
}

// 관측 본문의 배열 · 객체 원소 상한(ScanObservation). 열쇠는 칸 경로이고 배열 원소 · 맵 값은 `*` 다. 표에 없는 경로(모르는 칸 - 풀기가
// 어차피 거절한다)는 obsScanDefault 다. 상한은 꼴 검사(CheckObservation)의 상한과 같은 상수다 - 여기는 그 값을 넘는 원소를 담기 전에
// 멈추는 자리이고, 정확한 꼴 · 사유는 꼴 검사가 낸다.
const (
	obsScanDefault = 16 // 구조체 객체의 칸 수(가장 큰 워크트리가 13 칸)
	obsScanDepth   = 8  // 가장 깊은 경로는 worktrees.*.changed.delta.* (뿌리 포함 여섯 겹)
)

var obsScanMax = func() map[string]int {
	m := map[string]int{
		"repo_fingerprint":   model.ObsFingerprintsMax,
		"worktrees":          model.ObsWorktreesMax,
		"answers.ancestry":   model.ObsAncestryMax,
		"answers.files":      model.ObsFilesMax,
		"worktrees.*.errors": len(ObsAxisNames),
	}
	for _, tree := range []string{"default_branch.tree", "worktrees.*.tree"} {
		m[tree+".top"], m[tree+".present"] = model.ObsTopMax, model.ObsPresentMax
	}
	for _, axis := range []string{"changed", "uncommitted"} {
		m["worktrees.*."+axis+".paths"], m["worktrees.*."+axis+".delta"] = model.ObsAxisPathsMax, model.ObsAxisPathsMax
	}
	return m
}()

// obsScanMaps 는 열쇠가 칸 이름이 아니라 값인 객체(맵)의 경로다 - 그 원소의 경로는 `*` 로 접는다.
var obsScanMaps = map[string]bool{
	"default_branch.tree.present": true, "worktrees.*.tree.present": true, "worktrees.*.errors": true,
	"worktrees.*.changed.delta": true, "worktrees.*.uncommitted.delta": true,
}

// ScanObservation 은 관측 본문을 토큰 단위로 훑어, 어느 배열 · 객체든 원소가 상한(obsScanMax)을 넘거나 깊이가 obsScanDepth 를 넘는
// **그 원소에서** 멈춘다. 순수 함수다. 원소를 담지 않는다(풀기 전에 큰 슬라이스 · 맵을 만들지 않는다 - 8 MiB 안의 잘못된 배열 하나가
// 거절 전에 큰 할당을 일으키지 않게). 돌려주는 수는 멈춘(또는 다 읽은) 자리의 입력 오프셋이다. 뿌리 객체가 닫히면 끝난다(뒤 바이트는
// DecodeObservation 이 잰다). 거절은 *ObsDecodeError 다.
func ScanObservation(body []byte) (int64, error) {
	type frame struct {
		path        string
		arr, wanted bool // 배열인가 · (객체면) 다음 토큰이 칸 이름인가
		n, max      int
		key         string
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	var st []frame
	over := func(path string, max int) (int64, error) {
		if path == "" {
			path = "(뿌리)"
		}
		return dec.InputOffset(), obsDecodeBad(ObsBadField, fmt.Sprintf("%s: 원소가 상한(%d)을 넘었다", path, max),
			"상한 안으로 잘라(truncated) 보낸다.")
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return dec.InputOffset(), obsDecodeBad("bad_json", "관측 본문을 읽을 수 없다", "칸 이름과 타입을 확인해라.")
		}
		if d, ok := tok.(json.Delim); ok && (d == '}' || d == ']') {
			st = st[:len(st)-1]
			if len(st) == 0 {
				return dec.InputOffset(), nil
			}
			if top := &st[len(st)-1]; !top.arr {
				top.wanted = true
			}
			continue
		}
		path := ""
		if len(st) > 0 {
			f := &st[len(st)-1]
			if !f.arr && f.wanted {
				if f.n++; f.n > f.max {
					return over(f.path, f.max)
				}
				f.key, f.wanted = tok.(string), false
				continue
			}
			switch {
			case f.arr:
				if f.n++; f.n > f.max {
					return over(f.path, f.max)
				}
				path = f.path + ".*"
			case obsScanMaps[f.path]:
				path, f.wanted = f.path+".*", true
			default:
				path, f.wanted = strings.TrimPrefix(f.path+"."+f.key, "."), true
			}
		}
		if d, ok := tok.(json.Delim); ok {
			if len(st) >= obsScanDepth {
				return over(path, obsScanDepth)
			}
			max, ok := obsScanMax[path]
			if !ok {
				max = obsScanDefault
			}
			st = append(st, frame{path: path, arr: d == '[', wanted: d == '{', max: max})
		}
	}
}

// ObsRelPath 는 관측의 저장소 상대 경로 꼴(축 경로 · present 키)인가다 - 꼴 검사와 같은 규칙. 기기의 인코더가 보내기 전에 같은 함수로 거른다.
func ObsRelPath(p string) bool { return obsRelPath(p, model.ObsPathBytesMax) }

// ObsTopName 은 나무 축의 최상위 항목 이름(마디 하나) 꼴인가다 - 꼴 검사와 같은 규칙.
func ObsTopName(n string) bool {
	return obsRelPath(n, model.ObsPathBytesMax) && !strings.Contains(n, "/")
}

// ObsDevicePath 는 워크트리 경로(기기의 절대 경로) 꼴인가다 - 꼴 검사와 같은 규칙.
func ObsDevicePath(p string) bool {
	return p != "" && len(p) <= model.ObsPathBytesMax && !hasControl(p) && obsDevicePath(p)
}

// ObsRefName 은 브랜치 · 원격 이름 꼴인가다 - 꼴 검사와 같은 규칙.
func ObsRefName(s string) bool { return obsRef("", &s) == nil }
