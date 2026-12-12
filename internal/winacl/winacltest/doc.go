// Package winacltest 是 Windows 上与 DACL / 目录联接相关的测试辅助，供 internal/winacl 以及使用它的各包测试共用：
// 把测试自建的对象放宽（追加 Users 允许 ACE）、建立 NTFS 目录联接（Junction）、读取 DACL 摘要。
//
// 只能用于测试，并且只能作用于测试在 internal/testsandbox 私有临时目录里自己创建的对象；
// 不修改任何真实用户目录。实现只在 Windows 上编译，其他平台上本包没有任何导出。
package winacltest
