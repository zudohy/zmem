package mcp

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRuntimeURLResolution locks the client contract: runtime.json url wins
// and an addr-only file keeps the historical host:port fallback.
func TestRuntimeURLResolution(t *testing.T) {
	cases := []struct {
		name string
		file string
		want string
	}{
		{
			name: "url wins",
			file: `{"version":1,"addr":"127.0.0.1:1","url":"https://memory.example:7717","agents":{"main":"token"}}`,
			want: "https://memory.example:7717",
		},
		{
			name: "addr fallback",
			file: `{"version":1,"addr":"127.0.0.1:1","agents":{"main":"token"}}`,
			want: "127.0.0.1:1",
		},
		{
			name: "invalid url falls back to addr",
			file: `{"version":1,"addr":"127.0.0.1:2","url":"ftp://bad","agents":{"main":"token"}}`,
			want: "127.0.0.1:2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, runtimeFileName), []byte(tc.file), 0o600); err != nil {
				t.Fatalf("write runtime: %v", err)
			}
			resolved, failure := readRuntime(home)
			if failure != nil {
				t.Fatalf("readRuntime failure = %#v", failure)
			}
			if resolved.addr != tc.want {
				t.Fatalf("resolved address = %q, want %q", resolved.addr, tc.want)
			}
		})
	}
}
