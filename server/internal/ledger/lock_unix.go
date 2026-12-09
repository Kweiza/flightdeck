//go:build unix

package ledger

import "syscall"

// lockNoFollow 는 잠금 파일을 열 때 마지막 이름이 링크면 거절하게 한다.
const lockNoFollow = syscall.O_NOFOLLOW
