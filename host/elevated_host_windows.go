package main

// The elevated entry points (-install-elevated, -uninstall-elevated,
// -winusb-bind-attached, -driver-install-elevated) run with administrator
// rights, launched by Task Scheduler or UAC from a path a standard user can
// influence. Task Scheduler's own protection is the anchor for the helper
// task, but the executable it names is still resolved at run time, and so is
// the one UAC elevates. Before any of those modes does work, verifyElevatedHostInstall
// checks that the executable is the real thing: a regular file, not a reparse
// point, owned by an administrator-class identity, with no write ACE for
// anyone outside that circle.
//
// Two strictness levels. The task-launched bind and the driver install are
// always the installed copy, so they require exactly that (strict). The
// install and uninstall phases are launched by the user — UAC from the user's
// own executable, which may legitimately live in Downloads or a temp folder
// on a first install — so they check strictly only when the launcher already
// lives in the install directory, and otherwise only require a sound regular
// file (the user consented to that UAC prompt).
//
// The DACL walk is manual because x/sys/windows exposes no ACE iterator: the
// ACL size and the ACEs are reached through unsafe pointers. An object ACE
// granting write is rejected without decoding its SID (the installed copy
// should have none), and an ACE type this walk does not know is rejected too:
// a clear failure and a reinstall beat guessing at bytes from an attacker's
// file. Inherit-only ACEs are skipped — on a leaf file they propagate to
// nothing.
//
// Limits, stated plainly: the owner of a file can always rewrite its DACL,
// and an administrator can rewrite their own copy in Program Files. The check
// defeats the swappable-path and world-writable-folder attacks — a standard
// user or malware running as that user cannot write into the install folder
// — while Task Scheduler remains the anchor against a hostile administrator.

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// fileAttributeReparsePoint marks symlinks and junctions; an elevated
	// entry point must not be one.
	fileAttributeReparsePoint = 0x00000400
	// The object ACE types x/sys/windows does not name.
	aceTypeAccessAllowedObject = 5
	aceTypeAccessDeniedObject  = 6
	// aceFlagsInheritOnly: the ACE applies to children, never to the file.
	aceFlagsInheritOnly = 0x08
)

// hostWriteMask is the access that lets a trustee rewrite the installed
// copy or its security: data, EA, delete, and the descriptor rights.
const hostWriteMask = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA |
	windows.FILE_WRITE_EA | windows.DELETE | windows.WRITE_DAC |
	windows.WRITE_OWNER | windows.GENERIC_ALL | windows.GENERIC_WRITE

// verifyElevatedHostInstall checks the executable an elevated entry point is
// about to run as administrator. strict requires it to be the installed copy
// under %ProgramFiles%\DrawSplay; otherwise a launcher outside the install
// directory only has to be a sound regular file.
func verifyElevatedHostInstall(exe string, strict bool) error {
	if strings.TrimSpace(exe) == "" {
		return errors.New("no executable path resolved")
	}
	info, err := os.Lstat(exe)
	if err != nil {
		return fmt.Errorf("stat %s: %w", exe, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", exe)
	}
	name, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return fmt.Errorf("encode %s: %w", exe, err)
	}
	attrs, err := windows.GetFileAttributes(name)
	if err != nil {
		return fmt.Errorf("read attributes of %s: %w", exe, err)
	}
	if attrs&fileAttributeReparsePoint != 0 {
		return fmt.Errorf("%s is a reparse point", exe)
	}
	installDir := defaultInstallDir()
	if !pathWithin(exe, installDir) {
		if strict {
			return fmt.Errorf("%s is not the installed copy under %s", exe, installDir)
		}
		// The user launched this installer themselves and approved its UAC
		// prompt; the file checks above are all that apply.
		return nil
	}
	return verifyInstalledHostExe(exe)
}

// verifyInstalledHostExe checks the installed copy's security descriptor: an
// administrator-class owner and a DACL whose write-granting ACEs belong only
// to that circle.
func verifyInstalledHostExe(exe string) error {
	sd, err := windows.GetNamedSecurityInfo(exe, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read security info of %s: %w", exe, err)
	}
	if sd == nil {
		return fmt.Errorf("%s carries no security descriptor", exe)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read owner of %s: %w", exe, err)
	}
	if owner == nil {
		return fmt.Errorf("%s has no owner", exe)
	}
	if !isHostTrustee(owner) && !isCurrentUser(owner) {
		// The elevated installer is the user's own process, so a first
		// install can legitimately leave the copy owned by the user who ran
		// it. Owner and DACL together are the check; either identity above
		// counts as administrator-class here.
		return fmt.Errorf("%s is owned by %s, not an administrator identity", exe, owner.String())
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		// A null DACL (everyone has full access) and any descriptor
		// problem alike mean the DACL could not be verified.
		return fmt.Errorf("%s carries no usable DACL: %w", exe, err)
	}
	return verifyHostDACL(exe, dacl)
}

// isHostTrustee reports whether sid is an identity the installed copy may
// trust with write access: Administrators, SYSTEM, or a service account
// (S-1-5-80-*, including TrustedInstaller).
func isHostTrustee(sid *windows.SID) bool {
	if sid == nil {
		return false
	}
	switch sid.String() {
	case "S-1-5-32-544", "S-1-5-18": // Administrators, SYSTEM
		return true
	}
	return strings.HasPrefix(sid.String(), "S-1-5-80-")
}

// isCurrentUser reports whether sid is the SID of the process running the
// check.
func isCurrentUser(sid *windows.SID) bool {
	if sid == nil {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user.User.Sid == nil {
		return false
	}
	return user.User.Sid.String() == sid.String()
}

// verifyHostDACL walks the ACL and rejects any ACE granting write access
// (or an unknown ACE type) whose trustee is outside the host circle.
func verifyHostDACL(exe string, acl *windows.ACL) error {
	// aclSize is the ACL's private second field; AceCount is public.
	base := unsafe.Pointer(acl)
	aclSize := uintptr(*(*uint16)(unsafe.Pointer(unsafe.Add(base, 2))))
	if aclSize < unsafe.Sizeof(windows.ACL{}) {
		return fmt.Errorf("%s carries a malformed ACL", exe)
	}
	off := unsafe.Sizeof(windows.ACL{})
	for range int(acl.AceCount) {
		if off+unsafe.Sizeof(windows.ACE_HEADER{}) > aclSize {
			return fmt.Errorf("%s carries a truncated ACL", exe)
		}
		hdr := (*windows.ACE_HEADER)(unsafe.Add(base, off))
		aceSize := uintptr(hdr.AceSize)
		if aceSize < unsafe.Sizeof(windows.ACE_HEADER{}) || off+aceSize > aclSize {
			return fmt.Errorf("%s carries a malformed ACL", exe)
		}
		if err := checkHostACE(exe, hdr, unsafe.Add(base, off)); err != nil {
			return err
		}
		off += aceSize
	}
	return nil
}

// checkHostACE rejects one ACE granting write access to a non-trustee.
func checkHostACE(exe string, hdr *windows.ACE_HEADER, ace unsafe.Pointer) error {
	if hdr.AceFlags&aceFlagsInheritOnly != 0 {
		return nil // propagates to children; a leaf file has none
	}
	mask := *(*windows.ACCESS_MASK)(unsafe.Add(ace, unsafe.Sizeof(windows.ACE_HEADER{})))
	switch hdr.AceType {
	case windows.ACCESS_DENIED_ACE_TYPE, aceTypeAccessDeniedObject:
		// A deny ACE only takes access away, whoever its trustee is.
		return nil
	case windows.ACCESS_ALLOWED_ACE_TYPE:
		if uintptr(hdr.AceSize) < unsafe.Sizeof(windows.ACE_HEADER{})+4+8 {
			return fmt.Errorf("%s carries a malformed ACE of type %d", exe, hdr.AceType)
		}
		if mask&hostWriteMask != 0 {
			sid := (*windows.SID)(unsafe.Add(ace, unsafe.Sizeof(windows.ACE_HEADER{})+4))
			if !isHostTrustee(sid) {
				return fmt.Errorf("%s grants write access through ACE type %d to %s", exe, hdr.AceType, sid.String())
			}
		}
	case aceTypeAccessAllowedObject:
		// An object ACE carries a mask plus two GUIDs before its SID; a
		// write grant there is foreign without decoding which.
		if mask&hostWriteMask != 0 {
			return fmt.Errorf("%s grants write access through object ACE type %d", exe, hdr.AceType)
		}
	default:
		return fmt.Errorf("%s carries an unknown ACE type %d", exe, hdr.AceType)
	}
	return nil
}
