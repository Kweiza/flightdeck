//go:build !unix

package main

// tokenFileOpenFlags 는 readTokenFile 이 여는 플래그다. 이 플랫폼에는 O_NOFOLLOW 가 없어 readTokenFile 이 열기 전에 Lstat 으로
// 링크를 거른다.
const tokenFileOpenFlags = 0

// tokenFilePermsMeaningful 은 파일 권한 비트가 누가 읽을 수 있는지를 말하는가다. 윈도의 권한은 ACL 이라 Go 가 내는 비트(0666)가
// 아무 뜻이 없다 - 재면 모든 파일이 거절된다.
const tokenFilePermsMeaningful = false

// tokenFileNoFollow 는 tokenFileOpenFlags 가 링크를 따르지 않는가다.
const tokenFileNoFollow = false
