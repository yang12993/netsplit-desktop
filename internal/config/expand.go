package config

import (
	"os"
	"strings"
)

// ExpandPath expands Windows %VAR% segments and then $VAR / ${VAR}.
// Go's os.ExpandEnv leaves %VAR% unchanged, which breaks paths such as
// %LOCALAPPDATA%\Programs\antigravity\Antigravity.exe.
func ExpandPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '%' {
			end := strings.IndexByte(s[i+1:], '%')
			if end > 0 {
				name := s[i+1 : i+1+end]
				if !strings.ContainsAny(name, `\/`) {
					if val, ok := os.LookupEnv(name); ok {
						b.WriteString(val)
						i += end + 2
						continue
					}
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return os.ExpandEnv(b.String())
}
