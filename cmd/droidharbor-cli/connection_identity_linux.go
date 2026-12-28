//go:build linux

package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func processBirthIdentity(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	stat := string(data)
	closeParen := strings.LastIndexByte(stat, ')')
	if closeParen < 0 || closeParen+1 >= len(stat) {
		return "", errors.New("无法读取 Linux 进程身份")
	}
	fields := strings.Fields(stat[closeParen+1:])
	if len(fields) <= 19 {
		return "", errors.New("Linux 进程身份数据无效")
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return "", os.ErrProcessDone
	}
	if _, err = strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", errors.New("无法解析 Linux 进程创建时刻")
	}
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("无法读取 Linux boot identity: %w", err)
	}
	boot := strings.TrimSpace(string(bootID))
	if len(boot) != 36 || strings.Count(boot, "-") != 4 {
		return "", errors.New("Linux boot identity 无效")
	}
	return boot + ":" + fields[19], nil
}

func processIdentityMatches(pid int, birth string) (bool, error) {
	current, err := processBirthIdentity(pid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, os.ErrProcessDone) {
			return false, nil
		}
		return false, err
	}
	return birth != "" && current == birth, nil
}

func secureTaskDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("任务路径不是普通目录")
	}
	if info.Mode().Perm()&0077 != 0 {
		return errors.New("任务目录权限过宽；请设置为 0700")
	}
	return nil
}

func protectPrivatePath(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("私有路径不是普通文件")
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("私有路径权限过宽；请设置为 %04o", info.Mode().Perm()&0777&^0077)
	}
	return nil
}

func createPrivateDirectory(path string) error {
	if err := os.Mkdir(path, 0700); err != nil {
		return err
	}
	return secureTaskDirectory(path)
}

// Verify via /proc that the loopback TCP listener inode belongs to the task's
// own adb server process, independent of adb server-status availability.
func loopbackTCPListenerOwnedByPID(port, pid int) (bool, error) {
	if port <= 0 || port > 65535 || pid <= 0 {
		return false, nil
	}
	exact4, wildcard4, err := readProcNetTCPListeners("/proc/net/tcp", port, false)
	if err != nil {
		return false, err
	}
	exact, wildcard := exact4, wildcard4
	if len(exact) == 0 && len(wildcard) == 0 {
		exact6, wildcard6, err6 := readProcNetTCPListeners("/proc/net/tcp6", port, true)
		if err6 != nil && !errors.Is(err6, os.ErrNotExist) {
			return false, err6
		}
		exact, wildcard = exact6, wildcard6
	}
	if len(exact) == 0 && len(wildcard) == 0 {
		return false, nil
	}
	inodes, err := readPIDSocketInodes(pid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		return false, err
	}
	targets := exact
	if len(targets) == 0 {
		targets = wildcard
	}
	for _, inode := range targets {
		if _, ok := inodes[inode]; !ok {
			return false, nil
		}
	}
	return true, nil
}

func readProcNetTCPListeners(path string, port int, ipv6 bool) (exactInodes, wildcardInodes []string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	portHex := fmt.Sprintf("%04X", port)
	loopbackV4 := fmt.Sprintf("%08X", binary.NativeEndian.Uint32([]byte{127, 0, 0, 1}))
	loopbackHex := loopbackV4
	wildcardHex := "00000000"
	if ipv6 {
		v4MappedPrefix := fmt.Sprintf("%08X", binary.NativeEndian.Uint32([]byte{0, 0, 0xff, 0xff}))
		loopbackHex = "0000000000000000" + v4MappedPrefix + loopbackV4
		wildcardHex = "00000000000000000000000000000000"
	}
	lines := strings.Split(string(data), "\n")
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 10 || fields[3] != "0A" {
			continue
		}
		addrHex, pHex, ok := strings.Cut(fields[1], ":")
		if !ok || !strings.EqualFold(pHex, portHex) {
			continue
		}
		inode := fields[9]
		if inode == "" || inode == "0" {
			continue
		}
		if strings.EqualFold(addrHex, loopbackHex) {
			exactInodes = append(exactInodes, inode)
		} else if strings.EqualFold(addrHex, wildcardHex) {
			wildcardInodes = append(wildcardInodes, inode)
		}
	}
	return exactInodes, wildcardInodes, nil
}

func readPIDSocketInodes(pid int) (map[string]struct{}, error) {
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, err
	}
	inodes := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		target, linkErr := os.Readlink(filepath.Join(fdDir, entry.Name()))
		if linkErr != nil {
			if errors.Is(linkErr, os.ErrNotExist) {
				continue
			}
			return nil, linkErr
		}
		if strings.HasPrefix(target, "socket:[") && strings.HasSuffix(target, "]") {
			inodes[target[len("socket:["):len(target)-1]] = struct{}{}
		}
	}
	return inodes, nil
}
