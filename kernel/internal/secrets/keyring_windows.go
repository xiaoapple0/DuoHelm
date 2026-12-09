package secrets

import (
	"context"
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 后端：经 advapi32 的 CredWriteW / CredReadW / CredDeleteW 直接读写“凭据管理器”的 GENERIC 凭据，
// 纯 Go（NewLazySystemDLL，无 CGO，不起子进程）。TargetName 为 "DuoHelm:<id>"，UserName 为 id。
// 这些是同步系统调用，不响应 ctx；超时由 keyringStore.call 在外层处理。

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

type windowsKeyring struct{}

func newPlatformKeyring() (keyringBackend, error) { return windowsKeyring{}, nil }

func credTarget(id string) string { return KeyringService + ":" + id }

func (windowsKeyring) probe(context.Context) error {
	for _, p := range []*windows.LazyProc{procCredWriteW, procCredReadW, procCredDelete, procCredFree} {
		if err := p.Find(); err != nil {
			return fmt.Errorf("advapi32 缺少凭据 API：%w", err)
		}
	}
	return nil
}

func (windowsKeyring) set(_ context.Context, id string, value []byte) error {
	tn, err := windows.UTF16PtrFromString(credTarget(id))
	if err != nil {
		return err
	}
	un, err := windows.UTF16PtrFromString(id)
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
		return fmt.Errorf("CredWriteW: %w", callErr)
	}
	return nil
}

func (windowsKeyring) get(_ context.Context, id string) ([]byte, error) {
	tn, err := windows.UTF16PtrFromString(credTarget(id))
	if err != nil {
		return nil, err
	}
	var out *credentialW
	r, _, callErr := procCredReadW.Call(uintptr(unsafe.Pointer(tn)), credTypeGeneric, 0, uintptr(unsafe.Pointer(&out)))
	if r == 0 {
		if errors.Is(callErr, windows.ERROR_NOT_FOUND) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("CredReadW: %w", callErr)
	}
	defer procCredFree.Call(uintptr(unsafe.Pointer(out))) //nolint:errcheck // CredFree 没有返回值
	n := int(out.CredentialBlobSize)
	if n == 0 || out.CredentialBlob == nil {
		return []byte{}, nil
	}
	v := make([]byte, n)
	copy(v, unsafe.Slice(out.CredentialBlob, n))
	return v, nil
}

func (windowsKeyring) delete(_ context.Context, id string) error {
	tn, err := windows.UTF16PtrFromString(credTarget(id))
	if err != nil {
		return err
	}
	r, _, callErr := procCredDelete.Call(uintptr(unsafe.Pointer(tn)), credTypeGeneric, 0)
	if r == 0 {
		if errors.Is(callErr, windows.ERROR_NOT_FOUND) {
			return ErrNotFound
		}
		return fmt.Errorf("CredDeleteW: %w", callErr)
	}
	return nil
}
