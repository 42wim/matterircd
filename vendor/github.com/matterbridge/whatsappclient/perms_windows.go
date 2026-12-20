//go:build windows

package whatsappclient

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func restrictDirPerms(dir string) error {
	_, statErr := os.Stat(dir)
	existed := statErr == nil

	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return fmt.Errorf("whatsappclient: create state directory: %w", err)
	}

	if existed {
		return nil
	}

	return applyOwnerOnlyACL(dir, windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT)
}

func restrictFilePerms(path string) error {
	return applyOwnerOnlyACL(path, windows.NO_INHERITANCE)
}

func applyOwnerOnlyACL(path string, inheritance uint32) error {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("whatsappclient: get current user SID: %w", err)
	}

	access := []windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(tu.User.Sid),
			},
		},
	}

	dacl, err := windows.ACLFromEntries(access, nil)
	if err != nil {
		return fmt.Errorf("whatsappclient: build owner-only ACL: %w", err)
	}

	err = windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
	if err != nil {
		return fmt.Errorf("whatsappclient: set owner-only ACL on %s: %w", path, err)
	}

	return nil
}
