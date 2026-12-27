// Package eula records the one explicit Minecraft EULA acceptance. Agents can
// never accept; eula=true is generated only from a recorded acceptance.
package eula

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"mctest/internal/daemon/auth"
)

// Acceptance is the durable record written on admin acceptance.
type Acceptance struct {
	AcceptedAt     time.Time `json:"accepted_at"`
	AcceptedBy     string    `json:"accepted_by"`
	EulaTextSHA256 string    `json:"eula_text_sha256"`
}

// Status is what callers (provisioning, UI, CLI) check.
type Status struct {
	Accepted   bool
	Reason     string
	Acceptance *Acceptance
}

// Eula compares a stored acceptance against the EULA text currently shown.
type Eula struct {
	path string
	text string
}

// New builds an Eula reading/writing path and comparing against text.
func New(path, text string) *Eula { return &Eula{path: path, text: text} }

// Text is the EULA statement mctest presents and hashes. Changing it forces
// re-acceptance (status reason EULA_TEXT_CHANGED).
const Text = "Minecraft End User License Agreement - https://aka.ms/MinecraftEULA - accepting confirms you agree to its terms."

func (e *Eula) textHash() string {
	sum := sha256.Sum256([]byte(e.text))
	return hex.EncodeToString(sum[:])
}

// Status reports whether the current text has been accepted.
func (e *Eula) Status() (Status, error) {
	b, err := os.ReadFile(e.path)
	if errors.Is(err, os.ErrNotExist) {
		return Status{Reason: "EULA_NOT_ACCEPTED"}, nil
	}
	if err != nil {
		return Status{}, err
	}
	var acc Acceptance
	if err := json.Unmarshal(b, &acc); err != nil {
		return Status{Reason: "EULA_NOT_ACCEPTED"}, nil
	}
	if acc.EulaTextSHA256 != e.textHash() {
		return Status{Reason: "EULA_TEXT_CHANGED", Acceptance: &acc}, nil
	}
	// A record missing who accepted or when is not a valid acceptance (#79).
	if acc.AcceptedBy == "" || acc.AcceptedAt.IsZero() {
		return Status{Reason: "EULA_NOT_ACCEPTED"}, nil
	}
	return Status{Accepted: true, Acceptance: &acc}, nil
}

// Accepted is the EulaGate form used by provisioning.
func (e *Eula) Accepted() (bool, error) {
	st, err := e.Status()
	return st.Accepted, err
}

// Accept records acceptance. Admin credentials only - an agent can never
// accept the EULA on the user's behalf.
func (e *Eula) Accept(cred auth.Credential) (Acceptance, error) {
	if cred.Class != "admin" {
		return Acceptance{}, auth.Coded("FORBIDDEN_SCOPE", "only admin credentials may accept the Minecraft EULA")
	}
	acc := Acceptance{AcceptedAt: time.Now().UTC(), AcceptedBy: cred.ID, EulaTextSHA256: e.textHash()}
	b, err := json.MarshalIndent(acc, "", "  ")
	if err != nil {
		return Acceptance{}, err
	}
	if err := os.MkdirAll(filepath.Dir(e.path), 0o755); err != nil {
		return Acceptance{}, err
	}
	tmp := e.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return Acceptance{}, err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return Acceptance{}, err
	}
	// Fsync before the atomic rename so a power loss cannot lose the
	// acceptance record after the caller was told it was accepted (#79).
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return Acceptance{}, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return Acceptance{}, err
	}
	if err := os.Rename(tmp, e.path); err != nil {
		os.Remove(tmp)
		return Acceptance{}, err
	}
	return acc, nil
}

// GenerateEulaTxt renders eula.txt from an acceptance - the only source of
// eula=true.
func GenerateEulaTxt(a Acceptance) string {
	return fmt.Sprintf("#By changing the setting below to TRUE you are indicating your agreement to our EULA (https://aka.ms/MinecraftEULA).\n"+
		"# accepted_at=%s accepted_by=%s\n"+
		"eula=true\n", a.AcceptedAt.Format(time.RFC3339), a.AcceptedBy)
}
