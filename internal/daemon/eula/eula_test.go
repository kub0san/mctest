package eula

import (
	"path/filepath"
	"strings"
	"testing"

	"mctest/internal/daemon/auth"
)

func adminCred() auth.Credential { return auth.Credential{ID: "ui", Class: "admin"} }
func agentCred() auth.Credential { return auth.Credential{ID: "agent-x", Class: "agent"} }

func TestCreateBlockedWithoutEULA(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eula-acceptance.json")
	e := New(path, "the minecraft eula text")

	st, err := e.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st.Accepted {
		t.Fatal("must not be accepted before acceptance")
	}

	if _, err := e.Accept(agentCred()); err == nil || !strings.Contains(err.Error(), "FORBIDDEN_SCOPE") {
		t.Fatalf("agent accept err = %v, want FORBIDDEN_SCOPE", err)
	}

	acc, err := e.Accept(adminCred())
	if err != nil {
		t.Fatal(err)
	}
	st, err = e.Status()
	if err != nil || !st.Accepted {
		t.Fatalf("status after admin accept: %+v %v", st, err)
	}

	txt := GenerateEulaTxt(acc)
	if !strings.Contains(txt, "eula=true") {
		t.Fatalf("eula.txt generation must only ever produce eula=true from an acceptance: %q", txt)
	}
}

func TestEulaHashComparison(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eula-acceptance.json")
	e := New(path, "version one of the text")
	if _, err := e.Accept(adminCred()); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.Status(); !st.Accepted {
		t.Fatal("unchanged text must stay accepted")
	}

	e2 := New(path, "version two of the text")
	st, err := e2.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st.Accepted || st.Reason != "EULA_TEXT_CHANGED" {
		t.Fatalf("changed EULA text: %+v, want not accepted with EULA_TEXT_CHANGED", st)
	}
}
