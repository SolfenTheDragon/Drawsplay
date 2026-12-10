//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestVerifyElevatedHostInstallPaths(t *testing.T) {
	if err := verifyElevatedHostInstall("", false); err == nil {
		t.Error("empty path must fail")
	}
	dir := t.TempDir()
	if err := verifyElevatedHostInstall(dir, false); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("directory: %v", err)
	}
	file := filepath.Join(dir, "DrawSplay.exe")
	if err := os.WriteFile(file, []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Outside the install directory: the user-consented launcher passes the
	// file checks and nothing else.
	if err := verifyElevatedHostInstall(file, false); err != nil {
		t.Errorf("non-strict launcher: %v", err)
	}
	// Strict modes require the installed copy.
	if err := verifyElevatedHostInstall(file, true); err == nil || !strings.Contains(err.Error(), "not the installed copy") {
		t.Errorf("strict launcher: %v", err)
	}
}

func TestIsHostTrustee(t *testing.T) {
	trustees := []string{
		"S-1-5-32-544", // Administrators
		"S-1-5-18",     // SYSTEM
		"S-1-5-80-956008885-3384327178-285630666-710473911-902216478-66653258", // TrustedInstaller
	}
	for _, sid := range trustees {
		parsed, err := windows.StringToSid(sid)
		if err != nil {
			t.Fatal(err)
		}
		if !isHostTrustee(parsed) {
			t.Errorf("%s is not a host trustee", sid)
		}
	}
	foreign := []string{"S-1-5-32-545", "S-1-3-0", "S-1-1-0"}
	for _, sid := range foreign {
		parsed, err := windows.StringToSid(sid)
		if err != nil {
			t.Fatal(err)
		}
		if isHostTrustee(parsed) {
			t.Errorf("%s must not be a host trustee", sid)
		}
	}
	if isHostTrustee(nil) {
		t.Error("nil SID is not a host trustee")
	}
}

type aclEntry struct {
	aceType uint8
	flags   uint8
	mask    uint32
	sid     string
}

// sidByteLen is the raw length of a simple string SID: revision, identifier
// authority, sub-authority count, then the sub-authorities.
func sidByteLen(sid string) int {
	return 8 + 4*(len(strings.Split(sid, "-"))-2)
}

// buildTestACL lays out an ACL header plus one fixed-length ACE per entry.
func buildTestACL(t *testing.T, entries []aclEntry) *windows.ACL {
	t.Helper()
	size := int(unsafe.Sizeof(windows.ACL{}))
	for _, e := range entries {
		size += int(unsafe.Sizeof(windows.ACE_HEADER{})) + 4 + sidByteLen(e.sid)
	}
	buf := make([]byte, size)
	base := unsafe.Pointer(&buf[0])
	*(*byte)(base) = 2 // ACL revision
	*(*uint16)(unsafe.Add(base, 2)) = uint16(size)
	acl := (*windows.ACL)(base)
	acl.AceCount = uint16(len(entries))
	off := uintptr(unsafe.Sizeof(windows.ACL{}))
	for _, e := range entries {
		sid, err := windows.StringToSid(e.sid)
		if err != nil {
			t.Fatal(err)
		}
		sidLen := sidByteLen(e.sid)
		hdr := (*windows.ACE_HEADER)(unsafe.Add(base, off))
		hdr.AceType = e.aceType
		hdr.AceFlags = e.flags
		hdr.AceSize = uint16(unsafe.Sizeof(windows.ACE_HEADER{}) + 4 + uintptr(sidLen))
		*(*uint32)(unsafe.Add(base, off+4)) = e.mask
		copy(buf[off+8:off+8+uintptr(sidLen)], (*[4096]byte)(unsafe.Pointer(sid))[:sidLen])
		off += uintptr(hdr.AceSize)
	}
	return acl
}

func setTestDACL(t *testing.T, path string, entries []aclEntry) {
	t.Helper()
	acl := buildTestACL(t, entries)
	// Protected: without it Windows merges in the ACEs the temp directory
	// passes down, and those grant the running user write access.
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyInstalledHostExeDACL(t *testing.T) {
	const (
		fullControl = windows.GENERIC_ALL | 0xf01ff
		readExecute = 0x120089
	)
	clean := []aclEntry{
		{aceType: windows.ACCESS_ALLOWED_ACE_TYPE, mask: fullControl, sid: "S-1-5-32-544"},
		{aceType: windows.ACCESS_ALLOWED_ACE_TYPE, mask: fullControl, sid: "S-1-5-18"},
		{aceType: windows.ACCESS_ALLOWED_ACE_TYPE, mask: readExecute, sid: "S-1-5-32-545"},
		// Inherit-only on a leaf file propagates to nothing: skipped.
		{aceType: windows.ACCESS_ALLOWED_ACE_TYPE, flags: aceFlagsInheritOnly, mask: fullControl, sid: "S-1-3-0"},
	}
	// onFile cases also run end to end through a real file's security
	// descriptor. Windows refuses to set object ACEs and unknown ACE types on
	// a file, so those cases exercise the DACL walk alone.
	tests := []struct {
		name    string
		entries []aclEntry
		onFile  bool
		wantErr string
	}{
		{name: "clean", entries: clean, onFile: true},
		{name: "foreign write", entries: append(append([]aclEntry{}, clean...),
			aclEntry{aceType: windows.ACCESS_ALLOWED_ACE_TYPE, mask: windows.FILE_WRITE_DATA, sid: "S-1-5-32-545"}),
			onFile:  true,
			wantErr: "grants write access through ACE type 0 to S-1-5-32-545"},
		// Deny ACEs come first, in canonical order.
		{name: "foreign deny write", entries: append([]aclEntry{
			{aceType: windows.ACCESS_DENIED_ACE_TYPE, mask: windows.FILE_WRITE_DATA, sid: "S-1-5-32-545"}}, clean...),
			onFile: true},
		{name: "object ace deny write", entries: append(append([]aclEntry{}, clean...),
			aclEntry{aceType: aceTypeAccessDeniedObject, mask: fullControl, sid: "S-1-5-32-545"})},
		{name: "object ace write", entries: append(append([]aclEntry{}, clean...),
			aclEntry{aceType: aceTypeAccessAllowedObject, mask: fullControl, sid: "S-1-5-32-544"}),
			wantErr: "grants write access through object ACE type 5"},
		{name: "unknown ace type", entries: append(append([]aclEntry{}, clean...),
			aclEntry{aceType: 7, mask: readExecute, sid: "S-1-5-32-545"}),
			wantErr: "unknown ACE type 7"},
	}
	check := func(t *testing.T, wantErr string, err error) {
		t.Helper()
		switch {
		case wantErr == "" && err != nil:
			t.Errorf("want no error, got %v", err)
		case wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)):
			t.Errorf("want %q, got %v", wantErr, err)
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check(t, tt.wantErr, verifyHostDACL("host.exe", buildTestACL(t, tt.entries)))
			if !tt.onFile {
				return
			}
			file := filepath.Join(t.TempDir(), "host.exe")
			if err := os.WriteFile(file, []byte("MZ"), 0o600); err != nil {
				t.Fatal(err)
			}
			setTestDACL(t, file, tt.entries)
			check(t, tt.wantErr, verifyInstalledHostExe(file))
		})
	}
}
