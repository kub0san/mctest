package auth

import (
	"context"
	"testing"
)

func mustInternal(t *testing.T) Principal {
	t.Helper()
	p, ok := PrincipalFrom(WithInternalPrincipal(context.Background(), "test"))
	if !ok {
		t.Fatal("internal principal missing")
	}
	return p
}

func TestPrincipalContract(t *testing.T) {
	p := Principal{CredentialID: "c1", Class: "agent", SessionID: "s1"}
	ctx := WithPrincipal(context.Background(), p)
	if got, ok := PrincipalFrom(ctx); !ok || got != p {
		t.Fatalf("round trip %+v %v", got, ok)
	}
	if _, ok := PrincipalFrom(context.Background()); ok {
		t.Fatal("missing principal must be reported")
	}
	if err := AuthorizeAdmin(Principal{Class: "agent"}); CodeOf(err) != "FORBIDDEN_SCOPE" {
		t.Fatalf("got %v", err)
	}
	if err := AuthorizeAdmin(mustInternal(t)); err != nil {
		t.Fatalf("internal principal must pass admin gates: %v", err)
	}
	if err := AuthorizeAdmin(Principal{Class: "admin"}); err != nil {
		t.Fatalf("admin principal must pass admin gates: %v", err)
	}

	// Only WithInternalPrincipal may set Internal:true.
	internal := mustInternal(t)
	if !internal.Internal || internal.Reason == "" {
		t.Fatalf("internal principal must record a reason: %+v", internal)
	}
}
