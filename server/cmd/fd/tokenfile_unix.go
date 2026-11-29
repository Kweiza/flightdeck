//go:build unix

package main

import "syscall"

// tokenFileOpenFlags 는 readTokenFile 이 여는 플래그다 - 끝 마디의 심볼릭 링크를 따르지 않고(ELOOP), FIFO 에서 막히지 않는다.
const tokenFileOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// tokenFilePermsMeaningful 은 파일 권한 비트가 누가 읽을 수 있는지를 말하는가다.
const tokenFilePermsMeaningful = true

// tokenFileNoFollow 는 tokenFileOpenFlags 가 링크를 따르지 않는가다.
const tokenFileNoFollow = true
