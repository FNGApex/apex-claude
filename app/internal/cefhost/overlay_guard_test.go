//go:build cef && !windows

package cefhost

import "testing"

func TestShouldShowEmbeddedOnFocusGuard(t *testing.T) {
	tests := []struct {
		name      string
		hasBounds bool
		w, h      int
		bgMode    bool
		want      bool
	}{
		{
			name:      "never show before bounds synced",
			hasBounds: false,
			w:         800,
			h:         600,
			bgMode:    false,
			want:      false,
		},
		{
			name:      "never show with zero width",
			hasBounds: true,
			w:         0,
			h:         600,
			bgMode:    false,
			want:      false,
		},
		{
			name:      "never show with zero height",
			hasBounds: true,
			w:         800,
			h:         0,
			bgMode:    false,
			want:      false,
		},
		{
			name:      "never show with negative dimensions",
			hasBounds: true,
			w:         -10,
			h:         400,
			bgMode:    false,
			want:      false,
		},
		{
			name:      "never show in background mode even with valid bounds",
			hasBounds: true,
			w:         800,
			h:         600,
			bgMode:    true,
			want:      false,
		},
		{
			name:      "allow show in foreground mode with synced non-zero bounds",
			hasBounds: true,
			w:         800,
			h:         600,
			bgMode:    false,
			want:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldShowEmbeddedOnFocusForTest(tc.hasBounds, tc.w, tc.h, tc.bgMode)
			if got != tc.want {
				t.Fatalf("shouldShowEmbeddedOnFocus(%v, %d, %d, %v) = %v, want %v",
					tc.hasBounds, tc.w, tc.h, tc.bgMode, got, tc.want)
			}
		})
	}
}
