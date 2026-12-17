package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// 쓰기 본문 감사 - 쓰기 API 에 작성자 · 행위자 · 기기 칸을 만들지 않는다(DESIGN 「원칙 ①」). REST 핸들러가 본문을 읽는 자리
// (s.decode) 전부를 go/ast 로 훑어 그 본문 타입의 json 칸 이름을 모으고, 행위자 · 관측 축의 이름이 있으면 실패한다. 예외는 아래
// 표 하나다 - 그 칸은 자기 신고(claimed)로만 읽고 주체를 덮지 못한다는 것을 그 칸의 시험이 잰다(actor_test.go).

// forbiddenWriteFields 는 쓰기 본문에 없어야 할 칸 이름이다. 행위자(누가 · 어느 기기)는 토큰에서, 관측(branch · head …)은
// 서버가 git 에서 파생한다.
var forbiddenWriteFields = map[string]string{
	"actor": "행위자", "author": "행위자", "by": "행위자", "who": "행위자", "user": "행위자", "owner": "행위자",
	"account": "행위자", "account_id": "행위자", "created_by": "행위자", "via": "행위자",
	"machine": "기기", "machine_id": "기기", "hostname": "기기", "host": "기기",
	"branch": "관측", "head": "관측", "head_sha": "관측", "updated": "관측", "ahead": "관측", "behind": "관측", "dirty": "관측",
}

// claimedWriteFields 는 금지 이름이지만 남긴 칸이다: 본문 타입.칸 → 왜 남겼나. 늘리려면 그 칸이 주체를 못 덮는다는 시험을 함께 낸다.
var claimedWriteFields = map[string]string{
	"claimReleaseRequest.actor":     "선점 회수의 자기 신고 - 판단 본문 · 이벤트의 claimed_actor 로만 남는다",
	"laneReleaseRequest.actor":      "줄 행 회수의 자기 신고 - 판단 본문 · 이벤트의 claimed_actor 로만 남는다",
	"handleRemoveProject.actor":     "프로젝트 지우기의 자기 신고 - project.removed 의 claimed_actor 로만 남는다",
	"openSessionRequest.machine_id": "기기가 정해지지 않은 전환 단계 주체(공용 토큰 · 무인증)만 읽는다 - 기기 토큰이면 버리고 claimed_machine 으로 남긴다",
	"openSessionRequest.hostname":   "기기가 정해지지 않은 전환 단계 주체만 읽는다 - 기기 토큰이면 이름은 기기 행의 것이다",
	"actRequest.via": "답의 출처 갈래(board · chat)다 - 주체는 토큰에서 온다. chat 은 대화 증명(그 기기 토큰의 세션 행 · 지금 cc)과 물은 " +
		"대화 관문을 지나야 받는다(TestChatAnswerNeedsProofAndAsker)",
	"uiActRequest.via": "화면 쓰기는 actRequest 를 품는다 - 화면 세션은 기기가 없어 chat 증명이 안 선다(403, TestChatAnswerNeedsProofAndAsker)",
}

func TestWriteBodiesCarryNoActorOrObservationFields(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(apiSourceDir(t), "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	structs := bodyStructs(t, fset)
	var parsed []*ast.File
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, af)
	}

	sites, fields := 0, 0
	var bad, kept []string
	usedClaims := map[string]bool{}
	for _, af := range parsed {
		for _, d := range af.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !bodyDecoder(sel.Sel.Name) || len(call.Args) != 3 {
					return true
				}
				sites++
				un, ok := call.Args[2].(*ast.UnaryExpr)
				id, ok2 := func() (*ast.Ident, bool) {
					if !ok {
						return nil, false
					}
					i, ok := un.X.(*ast.Ident)
					return i, ok
				}()
				if !ok2 {
					t.Fatalf("%s: decode 의 셋째 인자가 &지역변수 가 아니다 - 감사가 본문 타입을 못 푼다", fset.Position(call.Pos()))
				}
				owner, st := resolveDecodeTarget(fn, id.Name, structs)
				if st == nil {
					t.Fatalf("%s: decode 대상 %s 의 구조체를 못 찾았다 - 감사가 이 본문을 못 본다", fset.Position(call.Pos()), id.Name)
				}
				for _, tag := range bodyTags(owner, st, structs) {
					fields++
					why, forbidden := forbiddenWriteFields[tag]
					if !forbidden {
						continue
					}
					key := owner + "." + tag
					if reason, ok := claimedWriteFields[key]; ok {
						usedClaims[key] = true
						kept = append(kept, key+" ("+reason+")")
						continue
					}
					bad = append(bad, key+" - "+why+" 칸")
				}
				return true
			})
		}
	}
	sort.Strings(kept)
	t.Logf("쓰기 본문 %d자리 · 칸 %d개를 훑었다. 금지 이름 위반 %d · 자기 신고로 남긴 칸 %d:\n  %s",
		sites, fields, len(bad), len(kept), strings.Join(kept, "\n  "))
	if sites < 20 {
		t.Fatalf("decode 자리가 %d개뿐이다 - 훑기가 무너졌다", sites)
	}
	for _, b := range bad {
		t.Errorf("쓰기 본문에 %s 가 있다 - 행위자는 토큰에서, 관측은 git 에서 온다(DESIGN 「원칙 ①」)", b)
	}
	for k := range claimedWriteFields {
		if !usedClaims[k] {
			t.Errorf("예외 표의 %s 가 어느 본문에도 없다 - 지워진 칸이면 표에서도 지워라", k)
		}
	}
}

// bodyStructs 는 본문 타입이 될 수 있는 구조체 전부다: 이 패키지의 것은 이름 그대로, 와이어 계약 패키지(model)의 것은 「model.이름」.
// 기기 API 처럼 본문 타입이 model 에 있으면 그 칸도 감사가 본다.
func bodyStructs(t *testing.T, fset *token.FileSet) map[string]*ast.StructType {
	t.Helper()
	structs := map[string]*ast.StructType{}
	for _, d := range []struct{ dir, prefix string }{{apiSourceDir(t), ""}, {filepath.Join(apiSourceDir(t), "..", "model"), "model."}} {
		files, err := filepath.Glob(filepath.Join(d.dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s 를 못 훑었다(%d 파일): %v", d.dir, len(files), err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			af, err := parser.ParseFile(fset, f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(af, func(n ast.Node) bool {
				if ts, ok := n.(*ast.TypeSpec); ok {
					if st, ok := ts.Type.(*ast.StructType); ok {
						structs[d.prefix+ts.Name.Name] = st
					}
				}
				return true
			})
		}
	}
	return structs
}

// resolveDecodeTarget 은 함수 안 `var <name> T` 의 구조체와 그 이름(이름 있는 타입이면 타입 이름 - model 의 것이면 「model.이름」, 이름
// 없는 구조체면 함수 이름)이다.
// bodyDecoder 는 요청 본문을 푸는 server 메서드 이름인가다(decode · 본문이 선택인 decodeOptional) - 본문 감사들이 이 하나로 자리를 찾는다.
// 새 본문 디코더를 더하면 여기 싣는다(안 실으면 그 본문이 감사 밖으로 빠진다).
func bodyDecoder(name string) bool { return name == "decode" || name == "decodeOptional" }

func resolveDecodeTarget(fn *ast.FuncDecl, name string, structs map[string]*ast.StructType) (string, *ast.StructType) {
	var owner string
	var out *ast.StructType
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || out != nil {
			return out == nil
		}
		for _, nm := range vs.Names {
			if nm.Name != name {
				continue
			}
			switch ty := vs.Type.(type) {
			case *ast.StructType:
				owner, out = fn.Name.Name, ty
			case *ast.Ident:
				owner, out = ty.Name, structs[ty.Name]
			case *ast.SelectorExpr:
				if pkg, ok := ty.X.(*ast.Ident); ok {
					owner = pkg.Name + "." + ty.Sel.Name
					out = structs[owner]
				}
			}
		}
		return true
	})
	return owner, out
}

// bodyTags 는 본문 타입 owner(resolveDecodeTarget 의 이름)의 구조체 st 와 그 칸이 가리키는 구조체의 json 이름 전부다. model 구조체 안의
// 칸 타입은 「model.이름」으로 찾는다(bodyStructs).
func bodyTags(owner string, st *ast.StructType, structs map[string]*ast.StructType) []string {
	pkg := ""
	if i := strings.LastIndex(owner, "."); i >= 0 {
		pkg = owner[:i+1]
	}
	return jsonTagsIn(st, pkg, structs, map[string]bool{})
}

func jsonTagsIn(st *ast.StructType, pkg string, structs map[string]*ast.StructType, seen map[string]bool) []string {
	var out []string
	for _, f := range st.Fields.List {
		if f.Tag != nil {
			raw, _ := strconv.Unquote(f.Tag.Value)
			if name, _, _ := strings.Cut(reflect.StructTag(raw).Get("json"), ","); name != "" && name != "-" {
				out = append(out, name)
			}
		}
		ty := f.Type
		for {
			switch x := ty.(type) {
			case *ast.StarExpr:
				ty = x.X
				continue
			case *ast.ArrayType:
				ty = x.Elt
				continue
			}
			break
		}
		key, inPkg := "", pkg
		switch x := ty.(type) {
		case *ast.StructType:
			out = append(out, jsonTagsIn(x, pkg, structs, seen)...)
		case *ast.Ident:
			key = pkg + x.Name
		case *ast.SelectorExpr:
			if p, ok := x.X.(*ast.Ident); ok {
				key, inPkg = p.Name+"."+x.Sel.Name, p.Name+"."
			}
		}
		if inner, ok := structs[key]; ok && key != "" && !seen[key] {
			seen[key] = true
			out = append(out, jsonTagsIn(inner, inPkg, structs, seen)...)
		}
	}
	return out
}

// claimedQueryKeys 는 금지 이름이지만 남긴 질의 · 폼 키다: 갈래(query|form):함수.키 → 왜 남겼나. 늘리려면 그 키가 주체를 못 덮는다는
// 시험을 함께 낸다(actor_test.go).
var claimedQueryKeys = map[string]string{
	"query:handleFindSession.machine": "기기가 정해지지 않은 전환 단계 주체만 읽는다 - 기기 토큰이면 토큰의 기기로 찾는다(machineOf)",
	"query:handleDeviceWorktrees.machine": "옛 machine id 의 자기 신고 - 주인 길(소유자 기기 · 전환 단계 주체)만 더해 읽고 소유자 밖 기기는 " +
		"토큰의 기기만 읽는다(service.JudgeWorktreeSuggest, TestWorktreesSeenReadsOnlyThisDevice)",
}

// TestQueryAndFormKeysCarryNoActorFields 는 본문 감사(위)의 짝이다: 핸들러가 읽는 질의 키(r.URL.Query() 의 Get · 색인, 질의를
// 읽는 도움 함수의 인자)와 폼 키(PostFormValue · FormValue)에도 행위자 · 관측 이름이 없다. internal/api 와 화면(internal/web)을
// 함께 훑는다. 도움 함수(requireQuery · queryBool …)는 이름으로 적지 않고 **모양으로** 찾는다 - 매개변수를 그대로 Query().Get 에
// 넘기는 함수다. 키가 글자 그대로도 상수도 아닌 자리는 감사가 못 읽은 것이라 실패한다(질의 전체를 훑는 검사기 JudgeURL 은 빼고).
func TestQueryAndFormKeysCarryNoActorFields(t *testing.T) {
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, dir := range []string{apiSourceDir(t), webSourceDir(t)} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			af, err := parser.ParseFile(fset, f, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			parsed = append(parsed, af)
		}
	}
	consts := map[string]string{}
	for _, af := range parsed {
		ast.Inspect(af, func(n ast.Node) bool {
			if vs, ok := n.(*ast.ValueSpec); ok {
				for i, nm := range vs.Names {
					if i < len(vs.Values) {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							consts[nm.Name], _ = strconv.Unquote(lit.Value)
						}
					}
				}
			}
			return true
		})
	}
	// isQuery 는 식이 질의 값(…Query() 또는 그것을 받은 지역 이름)인가다.
	isQuery := func(x ast.Expr, vars map[string]bool) bool {
		switch v := x.(type) {
		case *ast.CallExpr:
			sel, ok := v.Fun.(*ast.SelectorExpr)
			return ok && sel.Sel.Name == "Query" && len(v.Args) == 0
		case *ast.Ident:
			return vars[v.Name]
		}
		return false
	}
	queryVarsOf := func(fn *ast.FuncDecl) map[string]bool {
		vars := map[string]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok && len(as.Lhs) == len(as.Rhs) {
				for i, r := range as.Rhs {
					if id, ok := as.Lhs[i].(*ast.Ident); ok && isQuery(r, nil) {
						vars[id.Name] = true
					}
				}
			}
			return true
		})
		return vars
	}
	paramIndex := func(fn *ast.FuncDecl) map[string]int {
		out, i := map[string]int{}, 0
		for _, f := range fn.Type.Params.List {
			for _, nm := range f.Names {
				out[nm.Name] = i
				i++
			}
			if len(f.Names) == 0 {
				i++
			}
		}
		return out
	}
	// 1단계: 질의 도움 함수 - 매개변수 하나를 그대로 Query().Get 에 넘기는 함수와 그 매개변수 자리.
	helpers := map[string]int{}
	for _, af := range parsed {
		for _, d := range af.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			params, vars := paramIndex(fn), queryVarsOf(fn)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 1 {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Get" && isQuery(sel.X, vars) {
					if id, ok := call.Args[0].(*ast.Ident); ok {
						if i, ok := params[id.Name]; ok {
							helpers[fn.Name.Name] = i
						}
					}
				}
				return true
			})
		}
	}
	if len(helpers) < 3 {
		t.Fatalf("질의 도움 함수를 %d개만 찾았다(%v) - 훑기가 무너졌다", len(helpers), helpers)
	}

	// 2단계: 키를 모은다.
	keyOf := func(x ast.Expr) (string, bool) {
		switch v := x.(type) {
		case *ast.BasicLit:
			if v.Kind == token.STRING {
				s, err := strconv.Unquote(v.Value)
				return s, err == nil
			}
		case *ast.Ident:
			s, ok := consts[v.Name]
			return s, ok
		}
		return "", false
	}
	sites := 0
	var bad, kept []string
	used := map[string]bool{}
	for _, af := range parsed {
		for _, d := range af.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if _, helper := helpers[fn.Name.Name]; helper || fn.Name.Name == "JudgeURL" {
				continue // 도움 함수의 키는 부르는 자리에서 센다 · JudgeURL 은 질의 전체를 훑는 검사기다
			}
			vars := queryVarsOf(fn)
			record := func(kind string, x ast.Expr, at token.Pos) {
				k, ok := keyOf(x)
				if !ok {
					t.Errorf("%s: %s 키가 글자 그대로도 상수도 아니다 - 감사가 이 자리를 못 읽는다", fset.Position(at), kind)
					return
				}
				sites++
				why, forbidden := forbiddenWriteFields[k]
				if !forbidden {
					return
				}
				key := kind + ":" + fn.Name.Name + "." + k
				if reason, ok := claimedQueryKeys[key]; ok {
					used[key] = true
					kept = append(kept, key+" ("+reason+")")
					return
				}
				bad = append(bad, key+" - "+why+" 키")
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch v := n.(type) {
				case *ast.IndexExpr:
					if isQuery(v.X, vars) {
						record("query", v.Index, v.Pos())
					}
				case *ast.CallExpr:
					var name string
					var recv ast.Expr
					switch f := v.Fun.(type) {
					case *ast.SelectorExpr:
						name, recv = f.Sel.Name, f.X
					case *ast.Ident:
						name = f.Name
					}
					switch {
					case name == "Get" && recv != nil && isQuery(recv, vars) && len(v.Args) == 1:
						record("query", v.Args[0], v.Pos())
					case (name == "PostFormValue" || name == "FormValue") && len(v.Args) == 1:
						record("form", v.Args[0], v.Pos())
					default:
						if i, ok := helpers[name]; ok && i < len(v.Args) {
							record("query", v.Args[i], v.Pos())
						}
					}
				}
				return true
			})
		}
	}
	sort.Strings(kept)
	t.Logf("질의 · 폼 키 %d자리(도움 함수 %d개)를 훑었다. 금지 이름 위반 %d · 자기 신고로 남긴 키 %d:\n  %s",
		sites, len(helpers), len(bad), len(kept), strings.Join(kept, "\n  "))
	if sites < 30 {
		t.Fatalf("질의 · 폼 키가 %d자리뿐이다 - 훑기가 무너졌다", sites)
	}
	for _, b := range bad {
		t.Errorf("질의 · 폼에 %s 가 있다 - 행위자는 토큰에서, 관측은 git 에서 온다(DESIGN 「원칙 ①」)", b)
	}
	for k := range claimedQueryKeys {
		if !used[k] {
			t.Errorf("예외 표의 %s 가 어느 핸들러에도 없다 - 지워진 키면 표에서도 지워라", k)
		}
	}
}
