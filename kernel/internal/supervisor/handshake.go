package supervisor

import (
	"errors"
	"fmt"

	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// handshakeRequest 构造发给插件的 HandshakeRequest：字段 1 固定是主生命周期契约名，
// 精确的多契约版本放在 kernel_contracts（见 lifecycle.proto 的字段分工注释）。
func handshakeRequest(kernelVersion string, kernel map[string]manifest.SemVer) *pluginv1.HandshakeRequest {
	contracts := make(map[string]string, len(kernel))
	for name, v := range kernel {
		contracts[name] = v.String()
	}
	return &pluginv1.HandshakeRequest{
		ContractVersion: manifest.LifecycleContract,
		KernelVersion:   kernelVersion,
		KernelContracts: contracts,
	}
}

// validateHandshake 校验插件在 Handshake 里自报的身份与契约。任何不符都返回错误，调用方据此把插件置为 failed
// （握手内容与清单不符是确定性的，不重试）。校验是 fail-closed 的：缺失、无法解析的版本一律算不符。
//
// 规则：
//   - plugin_id、plugin_version 必须与清单逐字相等；
//   - contract_version（字段 1）必须是主生命周期契约名；
//   - 清单声明的每一份契约都必须出现在 contract_versions 里，版本必须是合法 SemVer，
//     大版本同时等于清单要求与内核登记的大版本，次版本不低于清单要求（清单 ^M.m 表示至少实现 M.m）。
//     插件多报的、清单没声明的契约被忽略（内核只按清单授权的契约与插件交互）。
func validateHandshake(m *manifest.Manifest, kernel map[string]manifest.SemVer, resp *pluginv1.HandshakeResponse) error {
	if resp == nil {
		return errors.New("握手响应为空")
	}
	var errs []error
	if got := resp.GetPluginId(); got != m.Plugin.ID {
		errs = append(errs, fmt.Errorf("plugin_id 不符：清单 %q，插件报告 %q", m.Plugin.ID, got))
	}
	if got := resp.GetPluginVersion(); got != m.Plugin.Version {
		errs = append(errs, fmt.Errorf("plugin_version 不符：清单 %q，插件报告 %q", m.Plugin.Version, got))
	}
	if got := resp.GetContractVersion(); got != manifest.LifecycleContract {
		errs = append(errs, fmt.Errorf("contract_version 不符：期望 %q，插件报告 %q", manifest.LifecycleContract, got))
	}
	reqs, err := m.ContractRequirements()
	if err != nil {
		errs = append(errs, err)
	}
	reported := resp.GetContractVersions()
	for _, req := range reqs {
		raw, ok := reported[req.Name]
		if !ok {
			errs = append(errs, fmt.Errorf("插件没有报告清单声明的契约 %s", req.Name))
			continue
		}
		have, err := manifest.ParseSemVer(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("契约 %s 的版本 %q 不合法：%w", req.Name, raw, err))
			continue
		}
		k, ok := kernel[req.Name]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("内核不支持契约 %s", req.Name))
		case have.Major != k.Major:
			errs = append(errs, fmt.Errorf("契约 %s：插件实现 %s，内核提供 %s，大版本不一致", req.Name, have, k))
		case have.Major != req.Major:
			errs = append(errs, fmt.Errorf("契约 %s：插件实现 %s，清单要求大版本 %d", req.Name, have, req.Major))
		case have.Minor < req.Minor:
			errs = append(errs, fmt.Errorf("契约 %s：插件实现 %s，低于清单要求的 ^%d.%d", req.Name, have, req.Major, req.Minor))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("握手校验失败：%w", errors.Join(errs...))
}
