package secrets

import (
	"errors"
	"io/fs"
	"testing"
)

// checkPrivateMode 是平台无关的纯函数：在任何平台都能验证权限规则本身。
func TestCheckPrivateMode(t *testing.T) {
	tests := []struct {
		mode    fs.FileMode
		wantErr bool
	}{
		{0o600, false},
		{0o400, false}, // 更窄的权限通过
		{0o200, false},
		{0o700, false}, // 属主位不限
		{0o640, true},
		{0o604, true},
		{0o644, true},
		{0o660, true},
		{0o666, true},
		{0o610, true},
		{0o601, true},
	}
	for _, c := range tests {
		err := checkPrivateMode("f", c.mode)
		if (err != nil) != c.wantErr {
			t.Errorf("mode %#o: err = %v, wantErr = %v", c.mode, err, c.wantErr)
		}
		if err != nil && !errors.Is(err, ErrInsecurePermissions) {
			t.Errorf("mode %#o: 期望 ErrInsecurePermissions，实际 %v", c.mode, err)
		}
	}
}
