package auth

import "testing"

func TestRole(t *testing.T) {
	a, err := New("main-token", "shared-token")
	if err != nil {
		t.Fatal(err)
	}
	role, ok := a.Role("main-token")
	if !ok || role != RoleMain {
		t.Fatalf("main token: role=%q ok=%v", role, ok)
	}
	role, ok = a.Role("shared-token")
	if !ok || role != RoleShared {
		t.Fatalf("shared token: role=%q ok=%v", role, ok)
	}
	for _, token := range []string{"", "nope", "main-token-extra", "main", "shared-token ", "MAIN-TOKEN"} {
		if _, ok := a.Role(token); ok {
			t.Fatalf("token %q was accepted", token)
		}
	}
}

func TestNewRejectsEmptyOrEqual(t *testing.T) {
	if _, err := New("", "shared"); err == nil {
		t.Fatal("empty main token was accepted")
	}
	if _, err := New("main", ""); err == nil {
		t.Fatal("empty shared token was accepted")
	}
	if _, err := New("same", "same"); err == nil {
		t.Fatal("equal tokens were accepted")
	}
}
