// Package observe 는 기기 관측 함수 하나(Observer.Once)다. 기기가 자기 저장소 하나를 채집해 그 저장소의 서버에 전체 스냅숏을
// PUT /api/v1/observations 로 올린다. 훅 자식 · fd observe · 요청 전 동기 관측이 모두 Once 만 부르고, Once 만 순번(seq)을 올린다.
//
// 규율:
//   - 순수(대상 판정 JudgeTarget · 물음 허용 PlanFrom · 송신 인코딩 Encode · 나이 판정 JudgeSend · 응답 분류 Classify · 상태 반영 Apply ·
//     예산)와 부작용(git · 파일 · HTTP)을 가른다. git 은 Git 인터페이스(gitreader 의 기기 정책 Reader)로만, HTTP 는 Sender 로만.
//   - 대상은 세션이 증명한 (origin, project) 하나다: 그 저장소의 마지막 세션 열기 응답(단서)이 채택한 프로젝트 · 기본 브랜치, 송신 자격은
//     설정의 그 origin 저장 토큰. 환경 덮어쓰기 · 단서 없음 · 같은 좌표를 두 저장소가 주장 · 묶기와 단서 불일치면 보내지 않는다.
//   - 보내는 바이트 = 검사한 바이트. 송신 인코더가 생략을 생략으로 내고(model.Field 의 MarshalJSON 은 누락을 null 로 낸다 - 쓰지 않는다),
//     최종 꼴을 서버와 같은 엄격 해석(judge.DecodeObservation) · 꼴 검사(judge.CheckObservation)로 잰 뒤 seq · age_ms 숫자만 박아 보낸다.
//   - 순번 · 상태 · 예산은 origin 단위 send.lock 안에서만 읽고 쓴다. 아웃박스 · 재전송은 없다: 나이가 5초를 넘으면 버리고 한 번만 다시
//     채집한다.
//   - 이 패키지는 cmd/fd 를 모른다. 송신 어댑터 · CLI · 훅은 부르는 쪽(cmd/fd)이다.
package observe
