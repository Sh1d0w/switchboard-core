package macagent

import (
	"fmt"
	"strings"
	"testing"
)

func TestFirstWords(t *testing.T) {
	var f firstWords
	for range 3 {
		if n, err := fmt.Fprint(&f, strings.Repeat("x", 3000)); n != 3000 || err != nil {
			t.Fatalf("a write: %d, %v", n, err)
		}
	}
	if f.Len() != 4<<10 {
		t.Errorf("kept %d bytes", f.Len())
	}
}
