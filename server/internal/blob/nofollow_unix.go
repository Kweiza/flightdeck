//go:build unix

package blob

import "syscall"

// openNoFollow 는 끝 마디가 링크면 열지 않는 열기 깃발이다(openRegular).
const openNoFollow = syscall.O_NOFOLLOW
