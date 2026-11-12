package daemon

import (
	"strings"
	"testing"
)

func TestContextQueryVariants(t *testing.T) {
	t.Run("long chinese question drops stop terms", func(t *testing.T) {
		variants := contextQueryVariants("为什么v2.2.1对话过程中不会读取记忆")
		if len(variants) == 0 {
			t.Fatal("no query variants")
		}
		if len(variants) > contextQueryFallbackLimit {
			t.Fatalf("variants = %v, want at most %d", variants, contextQueryFallbackLimit)
		}
		for _, banned := range []string{"为什么", "对话", "过程", "不会"} {
			for _, variant := range variants {
				if strings.Contains(variant, banned) {
					t.Fatalf("variants = %v, contains stop term %q", variants, banned)
				}
			}
		}
	})

	t.Run("latin question keeps entity words", func(t *testing.T) {
		variants := contextQueryVariants("How does Memory Inspector work?")
		joined := strings.ToLower(strings.Join(variants, " "))
		if !strings.Contains(joined, "memory") || !strings.Contains(joined, "inspector") {
			t.Fatalf("variants = %v, want memory and inspector", variants)
		}
		if strings.Contains(joined, "how") {
			t.Fatalf("variants = %v, retained question word", variants)
		}
	})
}
