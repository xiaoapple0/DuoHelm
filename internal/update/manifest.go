package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"time"
)

const (
	// SchemaVersion 是当前唯一支持的清单 schema 版本，其他值一律拒绝。
	SchemaVersion = 1
	// MaxManifestSize 是 manifest.json 与 manifest.json.sig 的字节数上限，超限在验签与解析之前就拒绝。
	MaxManifestSize = 1 << 20
	// MaxArtifactSize 是单个制品声明大小的上限（4 GiB）。
	MaxArtifactSize = 4 << 30
	// MaxArtifacts 是清单里制品条目数的上限。
	MaxArtifacts = 256
)

// 制品索引的取值集合。取值之外的条目整份清单作废，而不是被静默忽略：
// 未知的 os / arch / component / channel 说明清单来自更新的规格，旧客户端不应部分接受。
var (
	validOS         = map[string]bool{"windows": true, "darwin": true, "linux": true}
	validArch       = map[string]bool{"amd64": true, "arm64": true}
	validComponents = map[string]bool{"duohelm": true, "duohelm-desktop": true, "duohelm-gateway": true}
	validChannels   = map[string]bool{ChannelArchive: true, ChannelNSIS: true, ChannelMacOSApp: true, ChannelDeb: true}
	validFormats    = map[string]bool{"tar.gz": true, "zip": true, "exe": true, "dmg": true, "deb": true}
)

// 安装渠道。
const (
	ChannelArchive  = "archive"
	ChannelNSIS     = "nsis"
	ChannelMacOSApp = "macos-app"
	ChannelDeb      = "deb"
)

var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Artifact 是清单里的一个可下载制品，由 (OS, Arch, Component, Channel) 唯一索引。
type Artifact struct {
	OS        string
	Arch      string
	Component string
	Channel   string
	URL       string
	SHA256    string // 64 位小写十六进制
	Size      int64
	Format    string // tar.gz / zip / exe / dmg / deb
}

// Manifest 是验签并严格解析之后的更新清单。只能经 [Verifier.Open] 或 [Verifier.Check] 得到。
type Manifest struct {
	SchemaVersion  int
	Version        SemVer
	PublishedAt    time.Time
	ExpiresAt      time.Time
	MinFromVersion SemVer
	Artifacts      []Artifact
}

// Find 按四元组查找制品；没有则返回 false。
func (m *Manifest) Find(osName, arch, component, channel string) (Artifact, bool) {
	for _, a := range m.Artifacts {
		if a.OS == osName && a.Arch == arch && a.Component == component && a.Channel == channel {
			return a, true
		}
	}
	return Artifact{}, false
}

// wire 结构全部用指针，使“缺字段”与“null”都得到 nil 而不是零值（unknown 不等于 empty）。
type wireManifest struct {
	SchemaVersion  *int            `json:"schema_version"`
	Version        *string         `json:"version"`
	PublishedAt    *string         `json:"published_at"`
	ExpiresAt      *string         `json:"expires_at"`
	MinFromVersion *string         `json:"min_from_version"`
	Artifacts      *[]wireArtifact `json:"artifacts"`
}

type wireArtifact struct {
	OS        *string `json:"os"`
	Arch      *string `json:"arch"`
	Component *string `json:"component"`
	Channel   *string `json:"channel"`
	URL       *string `json:"url"`
	SHA256    *string `json:"sha256"`
	Size      *int64  `json:"size"`
	Format    *string `json:"format"`
}

var manifestKeys = map[string]map[string]bool{
	"": {"schema_version": true, "version": true, "published_at": true, "expires_at": true, "min_from_version": true, "artifacts": true},
	"artifacts[]": {"os": true, "arch": true, "component": true, "channel": true,
		"url": true, "sha256": true, "size": true, "format": true},
}

// parseManifest 严格解析已经通过验签的 manifest.json 原样字节。调用方必须先验签：本函数不做任何签名判断。
// 所有字段必填、键名大小写敏感、重复键与未知键一律拒绝；任何校验失败都包装 [ErrInvalidManifest]。
func parseManifest(raw []byte) (*Manifest, error) {
	m, err := parseManifestInner(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidManifest, err)
	}
	return m, nil
}

func parseManifestInner(raw []byte) (*Manifest, error) {
	if err := checkStrictKeys(raw, manifestKeys); err != nil {
		return nil, err
	}
	var w wireManifest
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, err
	}
	if w.SchemaVersion == nil || w.Version == nil || w.PublishedAt == nil || w.ExpiresAt == nil ||
		w.MinFromVersion == nil || w.Artifacts == nil {
		return nil, errors.New("缺少必填字段或字段为 null")
	}
	if *w.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("schema_version 必须是 %d，实际为 %d", SchemaVersion, *w.SchemaVersion)
	}
	var m Manifest
	m.SchemaVersion = *w.SchemaVersion
	var err error
	if m.Version, err = ParseSemVer(*w.Version); err != nil {
		return nil, fmt.Errorf("version：%w", err)
	}
	if m.MinFromVersion, err = ParseSemVer(*w.MinFromVersion); err != nil {
		return nil, fmt.Errorf("min_from_version：%w", err)
	}
	if m.MinFromVersion.Compare(m.Version) > 0 {
		return nil, fmt.Errorf("min_from_version %s 高于 version %s", m.MinFromVersion, m.Version)
	}
	if m.PublishedAt, err = time.Parse(time.RFC3339, *w.PublishedAt); err != nil {
		return nil, fmt.Errorf("published_at 必须是 RFC 3339 时间：%w", err)
	}
	if m.ExpiresAt, err = time.Parse(time.RFC3339, *w.ExpiresAt); err != nil {
		return nil, fmt.Errorf("expires_at 必须是 RFC 3339 时间：%w", err)
	}
	if !m.ExpiresAt.After(m.PublishedAt) {
		return nil, errors.New("expires_at 必须晚于 published_at")
	}
	arts := *w.Artifacts
	if len(arts) == 0 || len(arts) > MaxArtifacts {
		return nil, fmt.Errorf("artifacts 条目数必须在 1..%d 之间，实际为 %d", MaxArtifacts, len(arts))
	}
	seen := map[[4]string]bool{}
	for i, wa := range arts {
		a, err := convertArtifact(wa)
		if err != nil {
			return nil, fmt.Errorf("artifacts[%d]：%w", i, err)
		}
		key := [4]string{a.OS, a.Arch, a.Component, a.Channel}
		if seen[key] {
			return nil, fmt.Errorf("artifacts[%d] 的索引 %v 重复", i, key)
		}
		seen[key] = true
		m.Artifacts = append(m.Artifacts, a)
	}
	return &m, nil
}

func convertArtifact(w wireArtifact) (Artifact, error) {
	if w.OS == nil || w.Arch == nil || w.Component == nil || w.Channel == nil ||
		w.URL == nil || w.SHA256 == nil || w.Size == nil || w.Format == nil {
		return Artifact{}, errors.New("缺少必填字段或字段为 null")
	}
	a := Artifact{OS: *w.OS, Arch: *w.Arch, Component: *w.Component, Channel: *w.Channel,
		URL: *w.URL, SHA256: *w.SHA256, Size: *w.Size, Format: *w.Format}
	for _, c := range []struct {
		name string
		val  string
		set  map[string]bool
	}{{"os", a.OS, validOS}, {"arch", a.Arch, validArch}, {"component", a.Component, validComponents},
		{"channel", a.Channel, validChannels}, {"format", a.Format, validFormats}} {
		if !c.set[c.val] {
			return Artifact{}, fmt.Errorf("%s 取值 %q 不在允许集合内", c.name, c.val)
		}
	}
	if !sha256HexRe.MatchString(a.SHA256) {
		return Artifact{}, errors.New("sha256 必须是 64 位小写十六进制")
	}
	if a.Size <= 0 || a.Size > MaxArtifactSize {
		return Artifact{}, fmt.Errorf("size 必须在 1..%d 之间，实际为 %d", int64(MaxArtifactSize), a.Size)
	}
	u, err := url.Parse(a.URL)
	if err != nil {
		return Artifact{}, fmt.Errorf("url 非法：%w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return Artifact{}, errors.New("url 必须是带主机、不含用户信息与片段的绝对 http(s) 地址")
	}
	return a, nil
}
