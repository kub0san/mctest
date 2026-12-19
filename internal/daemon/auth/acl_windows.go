//go:build windows

package auth

import (
	"errors"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows token-information values that x/sys/windows does not expose.
// Stable ABI.
const (
	tokenQuery    = 0x0008
	tokenInfoUser = 1
)

type sidAndAttributes struct {
	Sid        *windows.SID
	Attributes uint32
}

type tokenUser struct {
	User sidAndAttributes
}

// SetOwnerOnly replaces the file's DACL with a single ACE granting full
// control to the current user only. On Windows the 0o600/0o700 permission
// bits are a no-op, so an explicit owner-only DACL is the only way to keep
// credential and token files out of other local users' reach when the data
// root is shared (the file's parent ACL is not altered here).
func SetOwnerOnly(path string) error {
	token, err := openProcessToken(tokenQuery)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(windows.Handle(token))

	// Query the current user's SID, which becomes the file's owner and the
	// sole ACE trustee.
	var size uint32
	_ = windows.GetTokenInformation(token, tokenInfoUser, nil, 0, &size)
	if size == 0 {
		return errors.New("auth: cannot query token user size")
	}
	buf := make([]byte, size)
	if err := windows.GetTokenInformation(token, tokenInfoUser, &buf[0], size, &size); err != nil {
		return err
	}
	sid := (*tokenUser)(unsafe.Pointer(&buf[0])).User.Sid

	// BuildSecurityDescriptor reads the trustee SID synchronously; pin it for
	// the duration of the call.
	var pinner runtime.Pinner
	pinner.Pin(unsafe.Pointer(sid))
	defer pinner.Unpin()

	trustee := windows.TRUSTEE{
		TrusteeForm:  windows.TRUSTEE_IS_SID,
		TrusteeType:  windows.TRUSTEE_IS_USER,
		TrusteeValue: windows.TrusteeValueFromSID(sid),
	}

	// One ACE: grant full control to the current user, not inherited, so the
	// file keeps an owner-only DACL even if the parent dir is shared.
	ea := windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee:           trustee,
	}

	sd, err := windows.BuildSecurityDescriptor(&trustee, nil, []windows.EXPLICIT_ACCESS{ea}, nil, nil)
	if err != nil {
		return err
	}

	ownerSid, _, err := sd.Owner()
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}

	return windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
		ownerSid, nil, dacl, nil,
	)
}

// openProcessToken is OpenProcessToken with the token as an out parameter
// (x/sys/windows returns only the error).
func openProcessToken(desiredAccess uint32) (windows.Token, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), desiredAccess, &token); err != nil {
		return 0, err
	}
	return token, nil
}
