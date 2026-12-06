package service

import "strings"

// lineBreaks 는 판단 본문에 끼우는 요청 글 칸에서 접는 줄바꿈이다.
var lineBreaks = strings.NewReplacer("\r\n", " / ", "\n", " / ", "\r", " / ")

// OneLine 은 요청 글 칸(사유 등)을 서버가 짓는 판단 본문의 한 줄에 끼울 꼴로 접는다. 순수 함수다. 줄바꿈을 ` / ` 로 바꾼다 - 사유 안의
// `그림: /로컬/경로` 같은 줄이 본문의 규약 줄(보드가 그림 · 파일로 그리는 줄)이 되지 않게 한다. 기기 쪽 첨부 바꾸기는 기기가 보내는 본문
// 칸만 보므로, 서버가 요청의 다른 칸을 본문에 옮겨 적는 자리는 여기서 막는다(선점 놓기 · 선점 회수 · 랜딩 줄 회수 · 보드 폐기).
func OneLine(s string) string { return lineBreaks.Replace(s) }
