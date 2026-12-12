package winacl

import (
	"errors"
	"strings"
	"testing"
)

const (
	me       = "S-1-5-21-1111111111-2222222222-3333333333-1001" // 注入的“当前用户”，与真实账户无关
	other    = "S-1-5-21-1111111111-2222222222-3333333333-1002"
	sidUsers = "S-1-5-32-545"
	sidAuth  = "S-1-5-11"
	sidWorld = "S-1-1-0"

	flagObjectInherit    = 0x01
	flagContainerInherit = 0x02
)

func allow(sid string, flags uint8) ace {
	return ace{typ: aceTypeAccessAllowed, flags: flags, sid: sid}
}
func deny(sid string) ace { return ace{typ: aceTypeAccessDenied, sid: sid} }

func TestEvaluate(t *testing.T) {
	inherit := uint8(flagObjectInherit | flagContainerInherit)
	inheritOnly := uint8(aceFlagInheritOnly | flagObjectInherit)
	tests := []struct {
		name        string
		d           descriptor
		wantErr     error    // errors.Is 目标；nil 表示应通过
		wantNotIs   error    // 不得满足的错误（区分“过宽”与“无法确认”）
		wantContain []string // 错误信息必须包含
	}{
		{name: "仅本人与 SYSTEM 通过",
			d: descriptor{owner: me, aces: []ace{allow(me, inherit), allow(sidSystem, inherit)}}},
		{name: "含 Administrators 通过",
			d: descriptor{owner: me, aces: []ace{allow(me, inherit), allow(sidSystem, inherit), allow(sidAdministrator, inherit)}}},
		{name: "所有者是 Administrators 通过（提权 runner 上新建对象的常见所有者）",
			d: descriptor{owner: sidAdministrator, aces: []ace{allow(me, 0)}}},
		{name: "SID 大小写不敏感",
			d: descriptor{owner: strings.ToLower(me), aces: []ace{allow(strings.ToLower(me), 0)}}},
		{name: "追加 Users 允许 ACE 过宽并列出 SID",
			d:       descriptor{owner: me, aces: []ace{allow(me, inherit), allow(sidSystem, inherit), allow(sidUsers, 0)}},
			wantErr: ErrInsecure, wantContain: []string{sidUsers, "/remove", `"*` + sidUsers + `"`}},
		{name: "Everyone 允许 ACE 过宽",
			d:       descriptor{owner: me, aces: []ace{allow(me, 0), allow(sidWorld, 0)}},
			wantErr: ErrInsecure, wantContain: []string{sidWorld}},
		{name: "Users 的 INHERIT_ONLY|OBJECT_INHERIT 允许 ACE 过宽",
			d:       descriptor{owner: me, aces: []ace{allow(me, inherit), allow(sidUsers, inheritOnly)}},
			wantErr: ErrInsecure, wantContain: []string{sidUsers}},
		{name: "Authenticated Users 的 INHERIT_ONLY 允许 ACE 过宽",
			d:       descriptor{owner: me, aces: []ace{allow(sidAuth, aceFlagInheritOnly)}},
			wantErr: ErrInsecure, wantContain: []string{sidAuth}},
		{name: "CREATOR OWNER 的 INHERIT_ONLY 允许 ACE 通过",
			d: descriptor{owner: me, aces: []ace{allow(me, inherit), allow(sidCreatorOwner, inheritOnly)}}},
		{name: "CREATOR OWNER 不带 INHERIT_ONLY 不豁免",
			d:       descriptor{owner: me, aces: []ace{allow(sidCreatorOwner, 0)}},
			wantErr: ErrInsecure, wantContain: []string{sidCreatorOwner}},
		{name: "白名单主体的 INHERIT_ONLY 允许 ACE 通过",
			d: descriptor{owner: me, aces: []ace{allow(sidSystem, inheritOnly), allow(me, inheritOnly)}}},
		{name: "deny ACE 不影响（含非白名单主体）",
			d: descriptor{owner: me, aces: []ace{deny(sidUsers), deny(sidWorld), allow(me, inherit)}}},
		{name: "无任何 ACE 的空 DACL 通过（没有人被允许）",
			d: descriptor{owner: me}},
		{name: "NULL DACL 过宽",
			d:       descriptor{owner: me, state: daclNull},
			wantErr: ErrInsecure, wantContain: []string{"NULL"}},
		{name: "缺失 DACL 过宽",
			d:       descriptor{owner: me, state: daclMissing},
			wantErr: ErrInsecure, wantContain: []string{"没有 DACL"}},
		{name: "未知 ACE 类型报错（对象 ACE）",
			d:       descriptor{owner: me, aces: []ace{allow(me, 0), {typ: 5}}},
			wantErr: errUnsupportedACE, wantNotIs: ErrInsecure, wantContain: []string{"类型为 5"}},
		{name: "未知 ACE 类型报错（回调 ACE）",
			d:       descriptor{owner: me, aces: []ace{{typ: 9, sid: me}}},
			wantErr: errUnsupportedACE},
		{name: "未知类型即使排在过宽 ACE 之后也报错而不是静默跳过",
			d:       descriptor{owner: me, aces: []ace{allow(me, 0), {typ: 0x11}}},
			wantErr: errUnsupportedACE},
		{name: "所有者既非当前用户也非 Administrators 过宽",
			d:       descriptor{owner: other, aces: []ace{allow(me, inherit)}},
			wantErr: ErrInsecure, wantContain: []string{other, "/setowner"}},
		{name: "所有者是 SYSTEM 也过宽（只放行当前用户与 Administrators）",
			d:       descriptor{owner: sidSystem, aces: []ace{allow(me, inherit)}},
			wantErr: ErrInsecure, wantContain: []string{sidSystem}},
		{name: "无法确认所有者过宽",
			d:       descriptor{aces: []ace{allow(me, 0)}},
			wantErr: ErrInsecure, wantContain: []string{"所有者"}},
		{name: "多条同一过宽 SID 只列一次",
			d:       descriptor{owner: me, aces: []ace{allow(sidUsers, 0), allow(sidUsers, inheritOnly), allow(other, 0)}},
			wantErr: ErrInsecure, wantContain: []string{sidUsers + "、" + other}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := evaluate(tt.d, me, `C:\p\dir`, true)
			if tt.wantErr == nil && tt.wantNotIs == nil && len(tt.wantContain) == 0 {
				if err != nil {
					t.Fatalf("应通过，得到 %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("应被拒绝，得到 nil")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("errors.Is(%v) = false: %v", tt.wantErr, err)
			}
			if tt.wantNotIs != nil && errors.Is(err, tt.wantNotIs) {
				t.Errorf("不应满足 errors.Is(%v): %v", tt.wantNotIs, err)
			}
			for _, s := range tt.wantContain {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("错误信息缺少 %q: %v", s, err)
				}
			}
		})
	}
}

// 零值描述符没有所有者，必须被拒绝：避免“通过”类用例退化成按零值也会通过的空壳。
func TestEvaluateZeroDescriptorRejected(t *testing.T) {
	if err := evaluate(descriptor{}, me, "x", true); !errors.Is(err, ErrInsecure) {
		t.Fatalf("零值描述符应被拒绝: %v", err)
	}
}

func TestRepairHintDistinguishesDirAndFile(t *testing.T) {
	dirHint := repairHint(`C:\d`, true, nil, false)
	fileHint := repairHint(`C:\f`, false, nil, false)
	for _, want := range []string{`/inheritance:r`, `"%USERNAME%:(OI)(CI)F"`, `"SYSTEM:(OI)(CI)F"`} {
		if !strings.Contains(dirHint, want) {
			t.Errorf("目录指引缺少 %q: %s", want, dirHint)
		}
	}
	if strings.Contains(fileHint, "(OI)") || strings.Contains(fileHint, "(CI)") {
		t.Errorf("文件指引不得带继承标志: %s", fileHint)
	}
	if !strings.Contains(fileHint, `"%USERNAME%:F"`) || !strings.Contains(fileHint, `"SYSTEM:F"`) {
		t.Errorf("文件指引应保留当前用户与 SYSTEM: %s", fileHint)
	}
}

func TestEvaluateFileHint(t *testing.T) {
	err := evaluate(descriptor{owner: me, aces: []ace{allow(sidUsers, 0)}}, me, `C:\f.txt`, false)
	if !errors.Is(err, ErrInsecure) || strings.Contains(err.Error(), "(OI)") {
		t.Fatalf("文件的过宽错误不应带目录指引: %v", err)
	}
}

// /setowner 是 icacls 的独立操作模式：所有者过宽时必须给出单独的一条命令，不能拼在 /inheritance、/grant 之后。
func TestRepairHintSetOwnerIsSeparateCommand(t *testing.T) {
	err := evaluate(descriptor{owner: other, aces: []ace{allow(me, 0)}}, me, `C:\d`, true)
	if !errors.Is(err, ErrInsecure) {
		t.Fatalf("所有者过宽应被拒绝: %v", err)
	}
	msg := err.Error()
	want := `icacls "C:\d" /setowner "%USERNAME%"`
	if !strings.Contains(msg, want) {
		t.Fatalf("应含独立的 setowner 命令 %q: %s", want, msg)
	}
	first, _, _ := strings.Cut(msg, "；所有者另用")
	if strings.Contains(first, "/setowner") {
		t.Errorf("/setowner 不应出现在第一条 icacls 命令里: %s", first)
	}
}
