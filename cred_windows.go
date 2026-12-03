//go:build windows

package main

// GitHub token storage in the Windows Credential Manager (SPEC
// section 8): the token is kept by the OS under the owner's account,
// never in profiles.json, a config file, or a log. Implemented with
// direct advapi32 calls so the app needs no third-party modules.

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	advapi32       = syscall.NewLazyDLL("advapi32.dll")
	procCredWrite  = advapi32.NewProc("CredWriteW")
	procCredRead   = advapi32.NewProc("CredReadW")
	procCredDelete = advapi32.NewProc("CredDeleteW")
	procCredFree   = advapi32.NewProc("CredFree")
)

// credTargetName is the Credential Manager target the token lives
// under. It names the app, not any person or account.
const credTargetName = "ApkBuilder/GitHubToken"

// credRefreshTargetName holds the GitHub OAuth refresh token
// (v0.9.30), beside the access token it renews.
const credRefreshTargetName = "ApkBuilder/GitHubRefreshToken"

// credQueueTargetName is the Credential Manager target for the
// remote build-queue token (v0.9.13). Same store, second entry.
const credQueueTargetName = "ApkBuilder/QueueToken"

const (
	credTypeGeneric         = 1
	credPersistLocalMachine = 2
)

// credentialStruct mirrors the Windows CREDENTIAL structure.
// THE FIELD ORDER IS THE API CONTRACT (fixed v0.9.38): in the
// real structure CredentialBlob sits between CredentialBlobSize
// and Persist. This struct previously declared CredentialBlob
// LAST, under a comment claiming that kept the offsets right —
// it did the opposite. Windows read the blob pointer from
// offset 40, where this struct kept AttributesCount (zero):
// a NULL blob with a nonzero size, so EVERY CredWrite failed
// with ERROR_INVALID_PARAMETER ("The parameter is
// incorrect"), and every CredRead took the UserName field for
// the blob. No token save ever landed — GitHub, queue, relay —
// from v0.9.5 until the failure finally became visible in
// v0.9.34's verified saves. The app ran on in-memory session
// tokens, which is why every restart looked like a logout.
type credentialStruct struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        syscall.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributesCount    uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

// Layout guards (v0.9.38): constant index assertions that
// fail to COMPILE if the struct ever drifts from the real
// CREDENTIAL layout again (offsets for 64-bit Windows).
var (
	_ = [1]byte{}[unsafe.Offsetof(credentialStruct{}.CredentialBlob)-40]
	_ = [1]byte{}[unsafe.Offsetof(credentialStruct{}.Persist)-48]
	_ = [1]byte{}[unsafe.Offsetof(credentialStruct{}.UserName)-72]
	_ = [1]byte{}[unsafe.Sizeof(credentialStruct{})-80]
)

// StoreGitHubToken saves the token in Credential Manager. An empty
// token deletes the stored entry instead.
func StoreGitHubToken(token string) error { return storeCred(credTargetName, token) }

// StoreGitHubRefreshToken saves the OAuth refresh token.
func StoreGitHubRefreshToken(token string) error { return storeCred(credRefreshTargetName, token) }

// StoreQueueToken saves the build-queue token (v0.9.13).
func StoreQueueToken(token string) error { return storeCred(credQueueTargetName, token) }

const credResultsTargetName = "ApkBuilder/ResultsToken"

// StoreResultsToken saves the build-results relay token (v0.9.31).
func StoreResultsToken(token string) error { return storeCred(credResultsTargetName, token) }

func storeCred(targetName, token string) error {
	if token == "" {
		return deleteCred(targetName)
	}
	target, err := syscall.UTF16PtrFromString(targetName)
	if err != nil {
		return err
	}
	blob, err := syscall.UTF16FromString(token)
	if err != nil {
		return err
	}
	blobBytes := unsafe.Slice((*byte)(unsafe.Pointer(&blob[0])), (len(blob)-1)*2)
	cred := credentialStruct{
		Type:               credTypeGeneric,
		TargetName:         target,
		CredentialBlobSize: uint32(len(blobBytes)),
		CredentialBlob:     &blobBytes[0],
		Persist:            credPersistLocalMachine,
		UserName:           target,
	}
	r, _, callErr := procCredWrite.Call(uintptr(unsafe.Pointer(&cred)), 0)
	if r == 0 {
		return fmt.Errorf("Credential Manager write failed: %v", callErr)
	}
	return nil
}

// LoadGitHubToken reads the stored token, returning "" when none is
// stored.
func LoadGitHubToken() (string, error) { return loadCred(credTargetName) }

// LoadGitHubRefreshToken reads the stored refresh token.
func LoadGitHubRefreshToken() (string, error) { return loadCred(credRefreshTargetName) }

// LoadQueueToken reads the build-queue token (v0.9.13).
func LoadQueueToken() (string, error) { return loadCred(credQueueTargetName) }

// LoadResultsToken reads the stored results-relay token.
func LoadResultsToken() (string, error) { return loadCred(credResultsTargetName) }

func loadCred(targetName string) (string, error) {
	target, err := syscall.UTF16PtrFromString(targetName)
	if err != nil {
		return "", err
	}
	var credPtr unsafe.Pointer
	r, _, callErr := procCredRead.Call(
		uintptr(unsafe.Pointer(target)),
		uintptr(credTypeGeneric),
		0,
		uintptr(unsafe.Pointer(&credPtr)),
	)
	if r == 0 {
		if callErr == syscall.Errno(1168) { // ERROR_NOT_FOUND
			return "", nil
		}
		return "", fmt.Errorf("Credential Manager read failed: %v", callErr)
	}
	defer procCredFree.Call(uintptr(credPtr))
	cred := (*credentialStruct)(credPtr)
	if cred.CredentialBlob == nil || cred.CredentialBlobSize == 0 {
		return "", nil
	}
	u16 := unsafe.Slice((*uint16)(unsafe.Pointer(cred.CredentialBlob)), cred.CredentialBlobSize/2)
	return syscall.UTF16ToString(u16), nil
}

// DeleteGitHubToken removes the stored token, if any.
func DeleteGitHubToken() error { return deleteCred(credTargetName) }

// DeleteGitHubRefreshToken removes the stored refresh token.
func DeleteGitHubRefreshToken() error { return deleteCred(credRefreshTargetName) }

// DeleteQueueToken removes the build-queue token (v0.9.13).
func DeleteQueueToken() error { return deleteCred(credQueueTargetName) }

// DeleteResultsToken removes the stored results-relay token.
func DeleteResultsToken() error { return deleteCred(credResultsTargetName) }

func deleteCred(targetName string) error {
	target, err := syscall.UTF16PtrFromString(targetName)
	if err != nil {
		return err
	}
	r, _, callErr := procCredDelete.Call(uintptr(unsafe.Pointer(target)), uintptr(credTypeGeneric), 0)
	if r == 0 {
		if callErr == syscall.Errno(1168) { // ERROR_NOT_FOUND: already gone
			return nil
		}
		return fmt.Errorf("Credential Manager delete failed: %v", callErr)
	}
	return nil
}

// CredentialStoreAvailable reports whether this build has an OS
// credential store. Always true on Windows.
func CredentialStoreAvailable() bool { return true }
