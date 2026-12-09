//go:build !unix

package blob

// openNoFollow 는 이 플랫폼에 없다 - openRegular 가 Lstat 과 연 파일을 맞대어 링크를 거른다.
const openNoFollow = 0
