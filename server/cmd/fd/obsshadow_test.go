package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// fd serve 의 관측 그림자 설정(obsShadowOptions): 비거나 꼴이 틀리면 끈다(옵션 0), 맞으면 그림자 · 추출 칸 두 옵션이다.
func TestObsShadowOptions(t *testing.T) {
	for _, c := range []struct {
		env      map[string]string
		opts     int
		warnCode string
	}{
		{map[string]string{}, 0, ""},
		{map[string]string{"FD_OBS_SHADOW": "  "}, 0, ""},
		{map[string]string{"FD_OBS_SHADOW": "bad id"}, 0, "bad_machine_id"},
		{map[string]string{"FD_OBS_SHADOW": strings.Repeat("m", 129)}, 0, "bad_machine_id"},
		{map[string]string{"FD_OBS_SHADOW": "m-1"}, 2, ""},
		{map[string]string{"FD_OBS_SHADOW": "m-1", "FD_OBS_SHADOW_EVERY": "5m"}, 2, ""},
		{map[string]string{"FD_OBS_SHADOW": "m-1", "FD_OBS_SHADOW_EVERY": "30s"}, 2, "bad_duration"},
		{map[string]string{"FD_OBS_SHADOW": "m-1", "FD_OBS_SHADOW_EVERY": "x"}, 2, "bad_duration"},
	} {
		var buf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&buf, nil))
		got := obsShadowOptions(func(k string) (string, bool) { v, ok := c.env[k]; return v, ok }, log)
		if len(got) != c.opts {
			t.Errorf("%v: 옵션 %d 개, 기대 %d", c.env, len(got), c.opts)
		}
		if c.warnCode == "" && buf.Len() != 0 || c.warnCode != "" && !strings.Contains(buf.String(), `"reason":"`+c.warnCode+`"`) {
			t.Errorf("%v: 경고 %q, 기대 사유 %q", c.env, buf.String(), c.warnCode)
		}
	}
}
