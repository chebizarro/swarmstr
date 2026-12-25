package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func desktopPipe(fd uintptr, _ bool) (*os.File, error) {
	h := windows.Handle(fd)
	kind, err := windows.GetFileType(h)
	if err != nil || kind != windows.FILE_TYPE_PIPE {
		return nil, errors.New("desktop handoff requires inherited pipe handles")
	}
	if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		return nil, err
	}
	return os.NewFile(fd, "desktop-handoff"), nil
}

// An elevated token can default new file ownership to Administrators even
// inside a user-owned directory. Handoff writers (including the state lock
// and atomic replacements) must create files owned by the actual user SID.
func useDesktopFileOwner() error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_ADJUST_DEFAULT, &token); err != nil {
		return err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	// TOKEN_OWNER contains one PSID.
	owner := user.User.Sid
	return windows.SetTokenInformation(token, windows.TokenOwner, (*byte)(unsafe.Pointer(&owner)), uint32(unsafe.Sizeof(owner)))
}

// Use local, owner-only directories for the state lock and setup documents.
// Temp-and-rename writers inherit the directory ACL, including on replacements.
func prepareDesktopPaths(stateDir string, files ...string) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid
	sd, err := windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P(A;OICI;FA;;;" + sid.String() + ")")
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	dirs := map[string]bool{stateDir: true}
	for _, file := range files {
		dirs[filepath.Dir(file)] = true
	}
	for dir := range dirs {
		if err := checkDesktopWindowsLocation(dir); err != nil {
			return err
		}
		name, err := windows.UTF16PtrFromString(dir)
		if err != nil {
			return err
		}
		if err := windows.CreateDirectory(name, &attrs); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return err
		}
		if err := desktopOwnerOnly(dir, sid, true); err != nil {
			return err
		}
	}
	for _, file := range append(files, filepath.Join(stateDir, "daemon.lock")) {
		if err := checkDesktopWindowsLocation(file); err != nil {
			return err
		}
		if err := desktopOwnerOnly(file, sid, false); err != nil && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return err
		}
	}
	return nil
}

func checkDesktopWindowsLocation(path string) error {
	volume := filepath.VolumeName(path)
	if len(volume) != 2 || volume[1] != ':' || windows.GetDriveType(windows.StringToUTF16Ptr(volume+"\\")) != windows.DRIVE_FIXED {
		return errors.New("desktop setup requires a local fixed drive")
	}
	for {
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return err
		}
		a, err := windows.GetFileAttributes(name)
		if err != nil && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) && !errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return err
		}
		if err == nil && a&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return errors.New("desktop setup refuses reparse points")
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

func desktopOwnerOnly(path string, sid *windows.SID, directory bool) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil || !sid.Equals(owner) {
		return errors.New("desktop setup location must be owned by the current user")
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil || acl.AceCount != 1 {
		return errors.New("desktop setup location requires an owner-only DACL")
	}
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, 0, &ace); err != nil {
		return err
	}
	if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !sid.Equals((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
		return errors.New("desktop setup location requires an owner-only DACL")
	}
	const inheritedByFilesAndDirs = 3 // OBJECT_INHERIT_ACE | CONTAINER_INHERIT_ACE
	if directory && ace.Header.AceFlags&inheritedByFilesAndDirs != inheritedByFilesAndDirs {
		return fmt.Errorf("desktop setup directory DACL must protect new files and directories")
	}
	return nil
}
