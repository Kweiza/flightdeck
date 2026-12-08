package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/lang"
)

// 서버 보드(GET /)의 페이지다. 문서는 정적이다 - 데이터는 스크립트가 화면 데이터 경로(ui/projects.json · ui/board.json · ui/item.json ·
// ui/progress.json · ui/judgments.json · ui/decisions.json, api 의 handlers_ui.go)에서 읽고, 화면 SSE(events?project=)는 「다시 읽어라」는 신호로만 쓴다.
//
// ★ 스크립트는 index.html 한 파일 안에 있다(빌드 도구 없음). 경로는 전부 상대 경로다 - 리버스 프록시의 경로 접두 뒤에서도 맞는 자리를
//   가리킨다(계정 화면 폼의 상대 action 과 같은 규율).
// ★ CSP 는 렌더가 끝난 문서에서 잰 인라인 스크립트 · 스타일의 해시만 허용한다. 문서가 요청마다 같으므로 처리기를 지을 때 한 번 잰다 -
//   손으로 적은 해시는 스크립트를 고친 날 조용히 그것을 막는다.

// BoardFile 은 보드 페이지 원본의 자리다(files 안).
const BoardFile = "assets/board/index.html"

// boardTpls 는 보드 페이지다. 색 토큰(palette)과 평문 알림 조각(transport)을 계정 화면과 함께 쓰려고 템플릿으로 읽는다 - 데이터 칸은 없다.
// 평문 알림이 꺼진 벌(false)과 켜진 벌(true)을 기동 때 짓는다(transportFuncs).
var boardTpls = map[bool]*template.Template{false: newBoardTpl(false), true: newBoardTpl(true)}

func newBoardTpl(plaintext bool) *template.Template {
	return template.Must(template.New("index.html").Funcs(transportFuncs(plaintext)).ParseFS(files, BoardFile, "palette.gohtml", "transport.gohtml"))
}

// boardDoc 은 처리기 하나가 내는 보드 문서와 그 CSP 다.
type boardDoc struct {
	body []byte
	csp  string
}

// newBoardDoc 은 언어 경계(lang.BoardHTML - 보드 문서 전용 표가 먼저)까지 지난 문서와 그 CSP 를 짓는다. 영어 화면은 스크립트 안 글자도 옮겨지므로(jsCatalog)
// 해시는 옮긴 뒤의 문서로 잰다. 평문 표지(plaintext)는 기동 때 벌마다 문서에 들어가고 CSP 도 벌마다 잰다. 지금은 두 벌의 해시가 같다
// (표지는 인라인 스크립트 · 스타일 덩이 밖이고, 그 색 규칙은 덩이 안에 늘 있다) - 표지나 색을 덩이 안에 조건으로 넣는 날에도 해시가
// 문서와 갈리지 않게 벌마다 잰다.
func newBoardDoc(l lang.Lang, plaintext bool) boardDoc {
	var buf bytes.Buffer
	if err := boardTpls[plaintext].Execute(&buf, nil); err != nil {
		panic("보드 페이지를 렌더하지 못했다: " + err.Error())
	}
	body := l.BoardHTML(buf.Bytes())
	return boardDoc{body: body, csp: BoardCSP(body)}
}

// BoardCSP 는 보드 문서의 Content-Security-Policy 다. 인라인 스크립트 · 스타일이 한 덩이씩이 아니면 죽는다(기동 때 - 요청 때가 아니라).
//
// ★ connect-src 'self' - 읽기 · SSE · 글 첨부 읽기(att/<sha>)는 같은 출처뿐이다. form-action 'self' - 로그아웃 폼. img-src · media-src 'self' -
// 그림은 이 서버의 ui/img(serveImage)와 첨부(att/<sha>), 영상은 첨부뿐이다. font-src 'self' - 글꼴은 이 서버의 ui/font(serveFont)뿐이다.
// ★ frame-src http: https: - 카드의 미리보기 틀(규약 줄 `미리보기:` 의 주소는 프로젝트마다 다른 서버라 원천을 못 박는다). data: · blob: ·
// javascript: 는 원천 목록 밖이다. 틀은 보드 스크립트의 한 자리(frameEl)만 짓고 sandbox 를 늘 달며, 사람이 [여기서 열기]를 누른 뒤에만 싣는다.
// 교차 출처 격리(COOP · COEP)는 그대로다 - 보드가 보안 문맥(TLS · 루프백)이면 미리보기 서버가 COEP 와 Cross-Origin-Resource-Policy: cross-origin 을
// 보내야 틀이 열린다(평문 사설망 보드는 브라우저가 격리 머리를 무시한다 - README 「서버 보드」).
func BoardCSP(doc []byte) string {
	return "default-src 'none'; script-src " + inlineHash(string(doc), "script") + "; style-src " + inlineHash(string(doc), "style") +
		"; connect-src 'self'; img-src 'self'; media-src 'self'; font-src 'self'; frame-src http: https:; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
}

// inlineHash 는 문서 안 <tag> 덩이 하나의 CSP 원천값(`'sha256-…'`)이다. 덩이가 없거나 둘 이상이면 죽는다.
func inlineHash(doc, tag string) string {
	open, end := "<"+tag+">", "</"+tag+">"
	if strings.Count(doc, open) != 1 {
		panic("보드 문서의 <" + tag + "> 덩이가 하나가 아니다 - CSP 해시가 한 덩이만 허용한다")
	}
	body, ok := inlineBlock(doc, tag)
	if !ok || strings.Contains(body, end) {
		panic("보드 문서의 <" + tag + "> 덩이를 못 찾았다")
	}
	return cspSource(body)
}

// inlineBlock 은 문서 안 첫 <tag>…</tag> 의 속이다.
func inlineBlock(doc, tag string) (string, bool) {
	_, rest, ok := strings.Cut(doc, "<"+tag+">")
	body, _, ok2 := strings.Cut(rest, "</"+tag+">")
	return body, ok && ok2
}

// cspSource 는 인라인 덩이 속의 CSP 해시 원천값이다.
func cspSource(body string) string {
	sum := sha256.Sum256([]byte(body))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

var boardSurface = surface{"보드", "보드를"}

// board 는 보드 페이지를 낸다. 앞선 게이트가 단 CSP(있으면)에 덧붙인다 - 계정 화면(renderScreen)과 같은 규칙.
func (h *handler) board(w http.ResponseWriter, r *http.Request) {
	csp := h.boardDoc.csp
	if prev := w.Header().Get("Content-Security-Policy"); prev != "" {
		csp = prev + "; " + csp
	}
	w.Header().Set("Content-Security-Policy", csp)
	h.writeHTML(r, w, h.boardDoc.body, http.StatusOK, "GET /", boardSurface)
}

// BoardImageDir 은 보드 그림의 자리다(files 안 - 대시보드 타일 넷 · 빈 상태). 이 자리에 실린 PNG 가 곧 허용 목록이다 - 보드 스크립트의
// DASH_IMAGES 와 시험이 맞댄다.
const BoardImageDir = "assets/board/img"

// BoardFontDir 은 보드 글꼴의 자리다(files 안 - Wanted Sans 서브셋 woff2 와 그 라이선스 OFL.txt). 실린 woff2 가 곧 허용 목록이다 - 보드
// 스타일의 @font-face 와 시험이 맞댄다. 글꼴은 같은 출처에서만 낸다(BoardCSP 의 font-src 'self') - 바깥 CDN 은 사설망 · 오프라인에서 첫
// 그리기를 붙잡고, 보드를 열 때마다 바깥에 접속 흔적을 남긴다.
const BoardFontDir = "assets/board/font"

// boardAsset 은 보드가 내는 파일 하나다(내용 · 내용에서 잰 ETag).
type boardAsset struct {
	body []byte
	etag string
}

// boardAssetSet 은 한 자리에 실린 한 꼴의 파일 묶음이다: 이름(확장자를 뺀) → 파일, 그리고 그 꼴의 확장자 · Content-Type.
type boardAssetSet struct {
	ext, contentType string
	byName           map[string]boardAsset
}

// boardImages · boardFonts 는 기동 때 한 번 읽는다(못 읽으면 죽는다 - 요청 때가 아니라).
var (
	boardImages = loadAssets(BoardImageDir, ".png", "image/png")
	boardFonts  = loadAssets(BoardFontDir, ".woff2", "font/woff2")
)

// loadAssets 는 dir 에 실린 ext 꼴 파일을 모두 읽는다. 다른 꼴(글꼴 곁의 OFL.txt 같은) · 하위 자리는 내지 않는다.
func loadAssets(dir, ext, contentType string) boardAssetSet {
	ents, err := files.ReadDir(dir)
	if err != nil {
		panic("보드 파일 자리 " + dir + " 를 못 읽었다: " + err.Error())
	}
	set := boardAssetSet{ext: ext, contentType: contentType, byName: map[string]boardAsset{}}
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ext)
		if !ok || name == "" || e.IsDir() {
			continue
		}
		b, err := files.ReadFile(dir + "/" + e.Name())
		if err != nil {
			panic("보드 파일 " + e.Name() + " 를 못 읽었다: " + err.Error())
		}
		sum := sha256.Sum256(b)
		set.byName[name] = boardAsset{body: b, etag: `"` + hex.EncodeToString(sum[:12]) + `"`}
	}
	return set
}

// BoardAssetCache 는 보드 그림 · 글꼴의 캐시 머리다: 이름이 고정이고 내용은 바이너리에 실려 판을 올릴 때만 바뀐다 - 하루 동안 다시 묻지 않고,
// 그 뒤엔 ETag(내용에서 잰 값)로 묻는다(304). 사람마다의 화면이라 공유 캐시에는 안 둔다(private).
const BoardAssetCache = "private, max-age=86400"

// serveImage 는 GET /ui/img/{name} 이다(serveAsset - 실린 PNG 만).
func (h *handler) serveImage(w http.ResponseWriter, r *http.Request) { h.serveAsset(w, r, boardImages) }

// serveFont 는 GET /ui/font/{name} 이다(serveAsset - 실린 woff2 만).
func (h *handler) serveFont(w http.ResponseWriter, r *http.Request) { h.serveAsset(w, r, boardFonts) }

// serveAsset 은 name 이 「<실린 이름><set.ext>」면 그 파일(조건부 요청은 ETag 로 304, Range 는 206), 그 밖은 404 다(경로를 되비추지 않는다 -
// notFound). nosniff 와 캐시 금지 머리는 앞선 화면 머리(api.ScreenHeaders)가 /ui/* 모두에 단다. 캐시 머리는 상태가 정해지는 자리
// (assetCacheWriter)에서 고른다 - 파일을 낸 응답(200 · 206 · 304)만 BoardAssetCache, 조건 · 범위가 안 맞은 오류(412 · 416)는 no-store 다.
// 무인증 401 · 없는 파일 404 는 처리기를 안 타거나 이 길 밖이라 no-store 그대로다(로그인 전 401 을 캐시하지 않는다).
func (h *handler) serveAsset(w http.ResponseWriter, r *http.Request, set boardAssetSet) {
	name, ok := strings.CutSuffix(r.PathValue("name"), set.ext)
	a, found := set.byName[name]
	if !ok || !found {
		h.notFound(w, r)
		return
	}
	w.Header().Set("Content-Type", set.contentType)
	w.Header().Set("ETag", a.etag)
	http.ServeContent(&assetCacheWriter{ResponseWriter: w}, r, "", time.Time{}, bytes.NewReader(a.body))
}

// assetCacheWriter 는 상태 코드가 정해질 때 캐시 머리를 단다: 파일을 낸 응답(200 · 206 · 304)은 BoardAssetCache, 그 밖은 no-store.
// http.ServeContent 가 오류 응답에서 Cache-Control 을 지우므로(앞선 화면 머리의 no-store 까지) 오류 쪽도 여기서 다시 단다.
type assetCacheWriter struct {
	http.ResponseWriter
	wrote bool
}

func (c *assetCacheWriter) WriteHeader(code int) {
	if !c.wrote {
		c.wrote = true
		switch code {
		case http.StatusOK, http.StatusPartialContent, http.StatusNotModified:
			c.Header().Set("Cache-Control", BoardAssetCache)
		default:
			c.Header().Set("Cache-Control", "no-store")
		}
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *assetCacheWriter) Write(b []byte) (int, error) {
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	return c.ResponseWriter.Write(b)
}

func (c *assetCacheWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }
