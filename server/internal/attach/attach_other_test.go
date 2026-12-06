//go:build !darwin && !linux

package attach

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/blob"
)

type noServer struct{ calls int }

func (s *noServer) Limits(context.Context) (blob.Limits, error) {
	s.calls++
	return blob.DefaultLimits, nil
}
func (s *noServer) Head(context.Context, string) (bool, error) { s.calls++; return false, nil }
func (s *noServer) Put(context.Context, string, io.Reader, int64) error {
	s.calls++
	return nil
}

// TestOtherOSRewritesWithoutUploading 은 같은 핸들 판정을 못 하는 OS 에서도 줄은 바뀌고(로컬 경로가 안 나간다) 서버 왕복은 없다는 것이다.
func TestOtherOSRewritesWithoutUploading(t *testing.T) {
	srv := &noServer{}
	run := NewRun(Env{Server: srv})
	defer run.Close()
	out := run.Body(context.Background(), `그림: C:\shots\a.png`, "")
	if strings.Contains(out, `C:\shots`) || !strings.Contains(out, ReasonOS) || srv.calls != 0 {
		t.Fatalf("다른 OS: %q · 서버 왕복 %d", out, srv.calls)
	}
}
