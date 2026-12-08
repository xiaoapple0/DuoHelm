//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 自研薄封装（Windows）：经 advapi32 的 CredWriteW / CredReadW / CredDeleteW 直接读写“凭据管理器”的 GENERIC 凭据，
// 纯 Go（NewLazySystemDLL，无 CGO）。TargetName = "<Service>:<account>"。

var (
	advapi32       = windows.NewLazySystemDLL("advapi32.dll")
	procCredWriteW = advapi32.NewProc("CredWriteW")
	procCredReadW  = advapi32.NewProc("CredReadW")
	procCredDelete = advapi32.NewProc("CredDeleteW")
	procCredFree   = advapi32.NewProc("CredFree")
)

const (
	credTypeGeneric         = 1
	credPersistLocalMachine = 2 // CRED_PERSIST_LOCAL_MACHINE：登录会话之外仍保留，且不漫游
)

// credentialW 对应 Win32 的 CREDENTIALW（字段顺序与对齐与 C 结构一致）。
type credentialW struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        windows.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

type nativeWindows struct{}

func openNativeStore(_ context.Context) (Store, string, error) {
	if err := advapi32.Load(); err != nil {
		return nil, "", err
	}
	return nativeWindows{}, "advapi32 CredWriteW / CredReadW / CredDeleteW（GENERIC，LOCAL_MACHINE）", nil
}

func target(account string) string { return Service + ":" + account }

func (nativeWindows) Set(account string, value []byte) error {
	tn, err := windows.UTF16PtrFromString(target(account))
	if err != nil {
		return err
	}
	un, err := windows.UTF16PtrFromString(account)
	if err != nil {
		return err
	}
	cred := credentialW{
		Type:               credTypeGeneric,
		TargetName:         tn,
		CredentialBlobSize: uint32(len(value)),
		Persist:            credPersistLocalMachine,
		UserName:           un,
	}
	if len(value) > 0 {
		cred.CredentialBlob = &value[0]
	}
	r, _, callErr := procCredWriteW.Call(uintptr(unsafe.Pointer(&cred)), 0)
	if r == 0 {
		return fmt.Errorf("CredWriteW 失败（值 %d 字节）：%w", len(value), callErr)
	}
	return nil
}

func (nativeWindows) Get(account string) ([]byte, error) {
	tn, err := windows.UTF16PtrFromString(target(account))
	if err != nil {
		return nil, err
	}
	var out *credentialW
	r, _, callErr := procCredReadW.Call(uintptr(unsafe.Pointer(tn)), credTypeGeneric, 0, uintptr(unsafe.Pointer(&out)))
	if r == 0 {
		if errors.Is(callErr, windows.ERROR_NOT_FOUND) {
			return nil, fmt.Errorf("%w（原始错误：%v）", ErrNotFound, callErr)
		}
		return nil, fmt.Errorf("CredReadW 失败：%w", callErr)
	}
	defer procCredFree.Call(uintptr(unsafe.Pointer(out))) //nolint:errcheck // CredFree 无返回值
	n := int(out.CredentialBlobSize)
	if n == 0 || out.CredentialBlob == nil {
		return []byte{}, nil
	}
	v := make([]byte, n)
	copy(v, unsafe.Slice(out.CredentialBlob, n))
	return v, nil
}

func (nativeWindows) Delete(account string) error {
	tn, err := windows.UTF16PtrFromString(target(account))
	if err != nil {
		return err
	}
	r, _, callErr := procCredDelete.Call(uintptr(unsafe.Pointer(tn)), credTypeGeneric, 0)
	if r == 0 {
		if errors.Is(callErr, syscall.Errno(windows.ERROR_NOT_FOUND)) {
			return fmt.Errorf("%w（原始错误：%v）", ErrNotFound, callErr)
		}
		return fmt.Errorf("CredDeleteW 失败：%w", callErr)
	}
	return nil
}

func (nativeWindows) Close() error { return nil }
