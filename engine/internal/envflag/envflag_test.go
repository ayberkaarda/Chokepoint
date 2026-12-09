package envflag

import (
	"testing"
	"time"
)

func TestDefaultsAndOverrides(t *testing.T) {
	t.Setenv("EF_S", "")
	t.Setenv("EF_F", "nope")
	t.Setenv("EF_D", "")
	if String("EF_S", "d") != "d" || Float("EF_F", 1.5) != 1.5 || Duration("EF_D", time.Second) != time.Second {
		t.Error("defaults not used")
	}
	t.Setenv("EF_S", "v")
	t.Setenv("EF_F", "0.25")
	t.Setenv("EF_D", "250ms")
	if String("EF_S", "d") != "v" || Float("EF_F", 1.5) != 0.25 || Duration("EF_D", time.Second) != 250*time.Millisecond {
		t.Error("environment not used")
	}
}
