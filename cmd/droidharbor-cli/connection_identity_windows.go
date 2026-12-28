//go:build windows

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	stillActiveExitCode      = 259
	afInet                   = 2
	tcpTableOwnerPIDListener = 3
	mibTCPStateListen        = 2
	mibTCPRowOwnerPIDSize    = 24
)

var (
	modIPHlpAPI             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetExtendedTcpTable = modIPHlpAPI.NewProc("GetExtendedTcpTable")
)

func processBirthIdentity(pid int) (string, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	return processBirthIdentityHandle(handle)
}

func processBirthIdentityHandle(handle windows.Handle) (string, error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return "", err
	}
	return fmt.Sprintf("%08x%08x", creation.HighDateTime, creation.LowDateTime), nil
}

func processIdentityMatches(pid int, birth string) (bool, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return false, nil
		}
		return false, err
	}
	defer windows.CloseHandle(handle)
	var exitCode uint32
	if err = windows.GetExitCodeProcess(handle, &exitCode); err != nil {
		return false, err
	}
	if exitCode != stillActiveExitCode {
		return false, nil
	}
	current, err := processBirthIdentityHandle(handle)
	if err != nil {
		return false, err
	}
	return birth != "" && current == birth, nil
}

func secureTaskDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("任务路径不是目录")
	}
	return setPrivateWindowsACL(path, true)
}

func protectPrivatePath(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return setPrivateWindowsACL(path, info.IsDir())
}

func createPrivateDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	return secureTaskDirectory(path)
}

func setPrivateWindowsACL(path string, directory bool) error {
	user := windows.GetCurrentProcessToken()
	tokenUser, err := user.GetTokenUser()
	if err != nil {
		return err
	}
	sid := tokenUser.User.Sid
	current, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if current == nil {
		return errors.New("任务路径没有 Windows 安全描述符")
	}
	owner, _, err := current.Owner()
	if err != nil {
		return err
	}
	information := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	// 已属于当前用户时只收紧 DACL；重复设置 owner 仍要求普通目录可能没有的 WRITE_OWNER。
	if !owner.Equals(sid) {
		information |= windows.OWNER_SECURITY_INFORMATION
	}
	inheritance := ""
	if directory {
		inheritance = "OICI"
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;" + inheritance + ";FA;;;" + sid.String() + ")")
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		information,
		sid, nil, dacl, nil)
}

// Verify at the OS TCP table layer that the loopback listener belongs to the
// task's own adb process, avoiding a dependency on newer adb subcommands.
func loopbackTCPListenerOwnedByPID(port, pid int) (bool, error) {
	if port <= 0 || port > 65535 || pid <= 0 {
		return false, nil
	}
	var size uint32 = 64 * 1024
	var buffer []byte
	for attempt := 0; attempt < 5; attempt++ {
		if int(size) < 4 {
			size = 64 * 1024
		}
		buffer = make([]byte, size)
		r1, _, _ := procGetExtendedTcpTable.Call(
			uintptr(unsafe.Pointer(&buffer[0])),
			uintptr(unsafe.Pointer(&size)),
			0,
			afInet,
			tcpTableOwnerPIDListener,
			0,
		)
		if r1 == 0 {
			return parseWindowsTCPListenerOwner(buffer, port, pid)
		}
		if windows.Errno(r1) != windows.ERROR_INSUFFICIENT_BUFFER {
			return false, windows.Errno(r1)
		}
	}
	return false, errors.New("TCP 监听表缓冲区持续不足")
}

func parseWindowsTCPListenerOwner(buffer []byte, port, pid int) (bool, error) {
	if len(buffer) < 4 {
		return false, errors.New("TCP 监听表响应不完整")
	}
	numEntries := binary.LittleEndian.Uint32(buffer[0:4])
	if uint64(numEntries)*mibTCPRowOwnerPIDSize > uint64(len(buffer)-4) {
		return false, errors.New("TCP 监听表条目越界")
	}
	count := int(numEntries)
	var exactMatched, exactConflict, wildcardMatched, wildcardConflict bool
	for i := 0; i < count; i++ {
		row := buffer[4+i*mibTCPRowOwnerPIDSize : 4+(i+1)*mibTCPRowOwnerPIDSize]
		if binary.LittleEndian.Uint32(row[0:4]) != mibTCPStateListen {
			continue
		}
		if int(binary.BigEndian.Uint16(row[8:10])) != port {
			continue
		}
		owner := int(binary.LittleEndian.Uint32(row[20:24]))
		isLoopback := row[4] == 127 && row[5] == 0 && row[6] == 0 && row[7] == 1
		isWildcard := row[4] == 0 && row[5] == 0 && row[6] == 0 && row[7] == 0
		if isLoopback {
			if owner == pid {
				exactMatched = true
			} else {
				exactConflict = true
			}
		} else if isWildcard {
			if owner == pid {
				wildcardMatched = true
			} else {
				wildcardConflict = true
			}
		}
	}
	if exactConflict {
		return false, nil
	}
	if exactMatched {
		return true, nil
	}
	return wildcardMatched && !wildcardConflict, nil
}
