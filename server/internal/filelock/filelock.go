// Package filelock 은 프로세스 사이의 논블로킹 배타 파일 잠금이다(유닉스 flock · Windows LockFileEx). 커널이 프로세스가 죽을 때
// 푼다. 아웃박스 · 설정 · 폴더 잠금(cmd/fd), 원장의 서버 잠금(store.HoldServerLock), 판단 원장 백업 자리 잠금(ledger.LockSpot)이
// 이 한 벌을 쓴다. 기다림(기한 · 간격)은 Acquire 하나에 있고, 파일을 여는 방식은 부르는 쪽마다 다르다.
//
// Supported 가 거짓인 플랫폼에서는 TryLock 이 늘 (false, nil) 이다 - 부르는 쪽이 Supported 로 먼저 가른다.
package filelock
