// Package guardtest 只含 desktop 模块的静态守卫测试，没有运行期代码。
//
// desktop/ 是独立 Go 模块（desktop/go.mod），根模块 internal/netguard 的静态扫描不会进入它，
// 所以这里放一份同口径的出站守卫：desktop/... 的非测试代码不得绕过 internal/netguard 直接拨号。
package guardtest
