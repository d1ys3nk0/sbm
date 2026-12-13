package controller

import "testing"

func TestPairCommandArguments(t *testing.T) {
	for _, args := range [][]string{{"-o", "office", "--policy", "travel"}, {"office", "-p", "travel"}} {
		got, err := parsePair(args)
		if err != nil || got != (pair{Profile: "office", Policy: "travel"}) {
			t.Fatalf("parsePair(%v) = %+v, %v", args, got, err)
		}
	}
	for _, args := range [][]string{{"office", "-o", "other"}, {"-p"}, {"-p", "../travel"}, {"--unknown"}} {
		if _, err := parsePair(args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestPairDefaultsAndAutostartAreIndependent(t *testing.T) {
	c := configuredController(t)
	if _, err := c.resolvePair(pair{Profile: "office"}); err == nil {
		t.Fatal("accepted incomplete initial pair")
	}
	want := pair{Profile: "office", Policy: "travel"}
	if err := writeJSON(c.path("desired.json"), preferences{pair: want, Autostart: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.resolvePair(pair{Policy: "local"}); err != nil || got != (pair{Profile: "office", Policy: "local"}) {
		t.Fatal("policy change lost remembered profile", err)
	}
	if got, err := c.resolvePair(pair{Profile: "home"}); err != nil || got != (pair{Profile: "home", Policy: "travel"}) {
		t.Fatal("profile change lost remembered policy", err)
	}
	status, err := StopOffline(t.Context(), c.root)
	if err != nil || status.SavedProfile != "" || status.SavedPolicy != "" || status.LastProfile != want.Profile || status.LastPolicy != want.Policy {
		t.Fatal("offline stop lost remembered selection", err)
	}
}
