package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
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
}

func TestWriteBodiesCarryNoActorOrObservationFields(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(apiSourceDir(t), "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	structs := map[string]*ast.StructType{}
	var parsed []*ast.File
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, af)
		ast.Inspect(af, func(n ast.Node) bool {
			if ts, ok := n.(*ast.TypeSpec); ok {
				if st, ok := ts.Type.(*ast.StructType); ok {
					structs[ts.Name.Name] = st
				}
			}
			return true
		})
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
				if !ok || sel.Sel.Name != "decode" || len(call.Args) != 3 {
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
				for _, tag := range jsonTagsOf(st, structs, map[string]bool{}) {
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

// resolveDecodeTarget 은 함수 안 `var <name> T` 의 구조체와 그 이름(이름 있는 타입이면 타입 이름, 이름 없는 구조체면 함수 이름)이다.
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
			}
		}
		return true
	})
	return owner, out
}

// jsonTagsOf 는 구조체(와 그 칸이 가리키는 이 패키지의 구조체)의 json 이름 전부다.
func jsonTagsOf(st *ast.StructType, structs map[string]*ast.StructType, seen map[string]bool) []string {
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
		switch x := ty.(type) {
		case *ast.StructType:
			out = append(out, jsonTagsOf(x, structs, seen)...)
		case *ast.Ident:
			if inner, ok := structs[x.Name]; ok && !seen[x.Name] {
				seen[x.Name] = true
				out = append(out, jsonTagsOf(inner, structs, seen)...)
			}
		}
	}
	return out
}
