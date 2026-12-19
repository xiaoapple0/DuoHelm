package update

import (
	"errors"
	"strings"
	"testing"
)

// 每个用例都是经过合法签名的清单：拒绝只能来自严格解析，而不是验签。
func TestOpenParsesValidManifest(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	m, sig := signed(t, validManifest())
	got, err := v.Open(m, sig)
	if err != nil {
		t.Fatal(err)
	}
	if got.SchemaVersion != 1 || got.Version.String() != "1.2.0" || got.MinFromVersion.String() != "1.0.0" || len(got.Artifacts) != 2 {
		t.Fatalf("解析结果不符：%+v", got)
	}
	a, ok := got.Find("windows", "amd64", "duohelm", "nsis")
	if !ok || a.Format != "exe" || a.SHA256 != goodSHA || a.Size != 1234 || !strings.HasPrefix(a.URL, "http://127.0.0.1:8080/") {
		t.Fatalf("Find 结果不符：%+v %v", a, ok)
	}
	if _, ok := got.Find("windows", "amd64", "duohelm", "archive"); ok {
		t.Error("不存在的索引不应命中")
	}
	if got.PublishedAt.Year() != 2027 || !got.ExpiresAt.After(got.PublishedAt) {
		t.Errorf("时间解析不符：%v %v", got.PublishedAt, got.ExpiresAt)
	}
}

func TestOpenRejectsInvalidManifestContent(t *testing.T) {
	art := func(m map[string]any) map[string]any { return m["artifacts"].([]any)[0].(map[string]any) }
	cases := map[string]string{
		"schema_version 为 2":     mutateManifest(t, func(m map[string]any) { m["schema_version"] = 2 }),
		"schema_version 为 0":     mutateManifest(t, func(m map[string]any) { m["schema_version"] = 0 }),
		"schema_version 为字符串":    mutateManifest(t, func(m map[string]any) { m["schema_version"] = "1" }),
		"schema_version 为小数":     replaceOnce(t, validManifest(), `"schema_version": 1`, `"schema_version": 1.0`),
		"version 带 v":            mutateManifest(t, func(m map[string]any) { m["version"] = "v1.2.0" }),
		"version 含构建元数据":         mutateManifest(t, func(m map[string]any) { m["version"] = "1.2.0+x" }),
		"version 为 dev":          mutateManifest(t, func(m map[string]any) { m["version"] = "dev" }),
		"min_from_version 非法":    mutateManifest(t, func(m map[string]any) { m["min_from_version"] = "1.0" }),
		"min_from_version 高于版本":  mutateManifest(t, func(m map[string]any) { m["min_from_version"] = "1.3.0" }),
		"published_at 非 RFC3339": mutateManifest(t, func(m map[string]any) { m["published_at"] = "2027-01-01" }),
		"expires_at 非 RFC3339":   mutateManifest(t, func(m map[string]any) { m["expires_at"] = "tomorrow" }),
		"expires_at 不晚于发布时间":     mutateManifest(t, func(m map[string]any) { m["expires_at"] = m["published_at"] }),
		"artifacts 为空":           mutateManifest(t, func(m map[string]any) { m["artifacts"] = []any{} }),
		"artifacts 为 null":       mutateManifest(t, func(m map[string]any) { m["artifacts"] = nil }),
		"artifacts 是对象":          mutateManifest(t, func(m map[string]any) { m["artifacts"] = map[string]any{} }),
		"artifacts 索引重复":         mutateManifest(t, func(m map[string]any) { m["artifacts"] = append(m["artifacts"].([]any), m["artifacts"].([]any)[0]) }),
		"os 未知":                  mutateManifest(t, func(m map[string]any) { art(m)["os"] = "freebsd" }),
		"arch 未知":                mutateManifest(t, func(m map[string]any) { art(m)["arch"] = "386" }),
		"component 未知":           mutateManifest(t, func(m map[string]any) { art(m)["component"] = "probes" }),
		"channel 未知":             mutateManifest(t, func(m map[string]any) { art(m)["channel"] = "msi" }),
		"format 未知":              mutateManifest(t, func(m map[string]any) { art(m)["format"] = "rar" }),
		"sha256 大写":              mutateManifest(t, func(m map[string]any) { art(m)["sha256"] = strings.ToUpper(goodSHA) }),
		"sha256 过短":              mutateManifest(t, func(m map[string]any) { art(m)["sha256"] = goodSHA[:63] }),
		"sha256 非十六进制":           mutateManifest(t, func(m map[string]any) { art(m)["sha256"] = strings.Repeat("g", 64) }),
		"size 为 0":               mutateManifest(t, func(m map[string]any) { art(m)["size"] = 0 }),
		"size 为负":                mutateManifest(t, func(m map[string]any) { art(m)["size"] = -1 }),
		"size 超上限":               mutateManifest(t, func(m map[string]any) { art(m)["size"] = int64(MaxArtifactSize) + 1 }),
		"size 为小数":               strings.Replace(validManifest(), `"size":1234`, `"size":1234.5`, 1),
		"url 为 file":             mutateManifest(t, func(m map[string]any) { art(m)["url"] = "file:///etc/passwd" }),
		"url 为相对路径":              mutateManifest(t, func(m map[string]any) { art(m)["url"] = "/a.tar.gz" }),
		"url 含用户信息":              mutateManifest(t, func(m map[string]any) { art(m)["url"] = "https://u:p@example.com/a" }),
		"url 无主机":                mutateManifest(t, func(m map[string]any) { art(m)["url"] = "https:///a" }),
		"url 含片段":                mutateManifest(t, func(m map[string]any) { art(m)["url"] = "https://example.com/a#x" }),
		"url 为空":                 mutateManifest(t, func(m map[string]any) { art(m)["url"] = "" }),
		"制品缺字段":                  mutateManifest(t, func(m map[string]any) { delete(art(m), "size") }),
		"制品字段为 null":             mutateManifest(t, func(m map[string]any) { art(m)["url"] = nil }),
		"制品多余字段":                 mutateManifest(t, func(m map[string]any) { art(m)["mirror"] = "x" }),
		"顶层缺字段":                  mutateManifest(t, func(m map[string]any) { delete(m, "expires_at") }),
		"顶层字段为 null":             mutateManifest(t, func(m map[string]any) { m["min_from_version"] = nil }),
		"顶层多余字段":                 mutateManifest(t, func(m map[string]any) { m["extra"] = true }),
		"键名大小写不符":                replaceOnce(t, validManifest(), `"version"`, `"Version"`),
		"制品键名大小写不符":              replaceOnce(t, validManifest(), `"sha256":"`+goodSHA+`","size":1234,"format":"tar.gz"`, `"SHA256":"`+goodSHA+`","size":1234,"format":"tar.gz"`),
		"顶层重复键":                  `{"version":"9.9.9",` + strings.TrimPrefix(validManifest(), "{"),
		"制品重复键":                  replaceOnce(t, validManifest(), `"os":"linux",`, `"os":"windows","os":"linux",`),
		"尾随内容":                   validManifest() + `{}`,
		"顶层不是对象":                 `[]`,
		"字符串里嵌套对象":               replaceOnce(t, validManifest(), `"version": "1.2.0"`, `"version": {"a":1}`),
		"artifacts 里嵌套对象":        replaceOnce(t, validManifest(), `"format":"tar.gz"}`, `"format":"tar.gz","x":{"a":1}}`),
	}
	v := newVerifier(t, testNow, "release")
	for name, raw := range cases {
		m, sig := signed(t, raw)
		if _, err := v.Open(m, sig); !errors.Is(err, ErrInvalidManifest) {
			t.Errorf("%s：期望 ErrInvalidManifest，实际 %v", name, err)
		}
	}
	// 基准用例本身必须通过，否则上面的拒绝可能只是 helper 输出坏了。
	m, sig := signed(t, validManifest())
	if _, err := v.Open(m, sig); err != nil {
		t.Fatalf("基准清单应通过：%v", err)
	}
	// 同一份合法清单被 mutateManifest 原样往返后也应通过，证明被拒绝的用例确实是因为被改动的那一处。
	m, sig = signed(t, mutateManifest(t, func(map[string]any) {}))
	if _, err := v.Open(m, sig); err != nil {
		t.Fatalf("往返后的基准清单应通过：%v", err)
	}
}

func TestOpenRejectsTooManyArtifacts(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	raw := mutateManifest(t, func(m map[string]any) {
		var arts []any
		for i := 0; i <= MaxArtifacts; i++ {
			arts = append(arts, m["artifacts"].([]any)[0])
		}
		m["artifacts"] = arts
	})
	m, sig := signed(t, raw)
	if _, err := v.Open(m, sig); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("条目过多应 ErrInvalidManifest，实际 %v", err)
	}
}

// 签名通过不代表可信地解析：UTF-8 BOM 与前导空白以外的内容必须被拒绝，BOM 不得被悄悄剥掉。
func TestOpenRejectsBOMPrefixedManifest(t *testing.T) {
	v := newVerifier(t, testNow, "release")
	m, sig := signed(t, "\xef\xbb\xbf"+validManifest())
	if _, err := v.Open(m, sig); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("带 BOM 的清单应 ErrInvalidManifest，实际 %v", err)
	}
}
