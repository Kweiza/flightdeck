//go:build !unix

package ledger

// lockNoFollow 는 유닉스 밖에서 0 이다 - os.OpenFile 이 링크 거절 플래그를 따로 받지 않는다.
const lockNoFollow = 0
