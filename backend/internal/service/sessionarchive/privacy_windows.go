//go:build windows

package sessionarchive

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows creation mode0600 does not replace an inherited DACL. Require an
// actual private ACL; this read-only check never broadens permissions.
func validatePrivateJournalDirectory(path string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return fmt.Errorf("cannot prove private journal ACL: %v", err)
	}
	defer func() { runtime.KeepAlive(sd) }()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	allowed := map[string]bool{user.User.Sid.String(): true, "S-1-5-18": true, "S-1-5-32-544": true}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !allowed[owner.String()] {
		return fmt.Errorf("journal owner is not the current user, SYSTEM, or Administrators")
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount == 0 {
		return fmt.Errorf("journal has no provably restrictive DACL")
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			return err
		}
		if ace == nil {
			return fmt.Errorf("journal DACL contains an unreadable ACE")
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("journal DACL contains an unsupported access rule")
		}
		if ace.Header.AceSize < 20 {
			return fmt.Errorf("journal DACL contains a truncated rule")
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		identity := sid.String()
		// CREATOR OWNER may appear as an inheritance-only template; only the
		// already-authorized principals can create a file in this directory.
		if identity == "S-1-3-0" && ace.Header.AceFlags&0x08 != 0 {
			continue
		}
		if ace.Mask != 0 && !allowed[identity] {
			return fmt.Errorf("journal permissions grant access outside current user, SYSTEM, and Administrators")
		}
	}
	return nil
}
