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

func TestIntAndBool(t *testing.T) {
	t.Setenv("CHOKEPOINT_TEST_INT", "42")
	t.Setenv("CHOKEPOINT_TEST_BOOL", "true")
	t.Setenv("CHOKEPOINT_TEST_BAD", "nope")
	if Int("CHOKEPOINT_TEST_INT", 1) != 42 || Int("CHOKEPOINT_TEST_BAD", 1) != 1 || Int("CHOKEPOINT_TEST_UNSET", 7) != 7 {
		t.Error("Int")
	}
	if !Bool("CHOKEPOINT_TEST_BOOL", false) || !Bool("CHOKEPOINT_TEST_BAD", true) || Bool("CHOKEPOINT_TEST_UNSET", false) {
		t.Error("Bool")
	}
}
