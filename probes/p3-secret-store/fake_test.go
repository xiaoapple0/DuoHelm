package main

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// fakeStore 是内存假 Store，用若干开关构造“坏实现”，验证检查项能真的判 FAIL。
type fakeStore struct {
	mu sync.Mutex
	m  map[string][]byte

	maxLen         int  // >0：超过则 Set 返回错误
	errEchoesValue bool // 超限错误里带上值（泄漏）
	truncate       int  // >0：静默截断到该长度
	caseInsensitiv bool
	missingNil     bool // 读不存在的条目：返回 (nil, nil)
	missingOther   bool // 读不存在的条目：返回一个无法区分的普通错误
	noDelete       bool // Delete 是空操作（清理失败）
	hangGet        <-chan struct{}
}

func newFakeStore() *fakeStore { return &fakeStore{m: map[string][]byte{}} }

func (f *fakeStore) key(a string) string {
	if f.caseInsensitiv {
		return strings.ToLower(a)
	}
	return a
}

func (f *fakeStore) Set(account string, value []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.maxLen > 0 && len(value) > f.maxLen {
		if f.errEchoesValue {
			return fmt.Errorf("value too big: %s", value[:min(len(value), 40)])
		}
		return errors.New("value too big")
	}
	v := append([]byte(nil), value...)
	if f.truncate > 0 && len(v) > f.truncate {
		v = v[:f.truncate]
	}
	f.m[f.key(account)] = v
	return nil
}

func (f *fakeStore) Get(account string) ([]byte, error) {
	if f.hangGet != nil {
		<-f.hangGet
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.m[f.key(account)]
	if !ok {
		switch {
		case f.missingNil:
			return nil, nil
		case f.missingOther:
			return nil, errors.New("secret not found in keyring (unmapped)")
		}
		return nil, ErrNotFound
	}
	return bytes.Clone(v), nil
}

func (f *fakeStore) Delete(account string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noDelete {
		return nil
	}
	if _, ok := f.m[f.key(account)]; !ok {
		return ErrNotFound
	}
	delete(f.m, f.key(account))
	return nil
}

func (f *fakeStore) Close() error { return nil }

func (f *fakeStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.m)
}

// fakeDupStore 模拟 Windows 凭据管理器的怪癖：写入按“精确名”覆盖，但读取与删除按“不区分大小写”命中第一条。
// 于是只差大小写的两个名字会各占一条，删一次之后同名读取仍然能读到另一条。
type fakeDupStore struct {
	mu      sync.Mutex
	entries []dupEntry
}

type dupEntry struct {
	name string
	v    []byte
}

func (f *fakeDupStore) find(account string) int {
	for i, e := range f.entries {
		if strings.EqualFold(e.name, account) {
			return i
		}
	}
	return -1
}

func (f *fakeDupStore) Set(account string, value []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, e := range f.entries {
		if e.name == account {
			f.entries[i].v = bytes.Clone(value)
			return nil
		}
	}
	f.entries = append(f.entries, dupEntry{account, bytes.Clone(value)})
	return nil
}

func (f *fakeDupStore) Get(account string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := f.find(account); i >= 0 {
		return bytes.Clone(f.entries[i].v), nil
	}
	return nil, ErrNotFound
}

func (f *fakeDupStore) Delete(account string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.find(account)
	if i < 0 {
		return ErrNotFound
	}
	f.entries = append(f.entries[:i], f.entries[i+1:]...)
	return nil
}

func (f *fakeDupStore) Close() error { return nil }
