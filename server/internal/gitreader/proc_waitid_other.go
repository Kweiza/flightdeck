//go:build unix && !linux && !darwin

package gitreader

// waitExited 는 리눅스 · 다윈 밖의 유닉스에서 errNoWaitid 다 - run 은 옛 길(Wait 뒤 그룹 kill)로 간다(proc_unix.go).
func waitExited(int) error { return errNoWaitid }
