//go:build !unix

package observe

// DirIdentity 는 이 플랫폼에서 재지 않는다(빈 글) - 같은 경로 재클론은 채집의 뿌리 커밋 맞대기만 가른다.
func DirIdentity(string) string { return "" }
