package pluginipc

import "strings"

// 拉起插件的 Python 解释器进程时统一设置的环境变量（内核 supervisor 与网关 host 共用同一份，不各写一遍）。
const (
	// EnvPythonUnbuffered 让解释器的 stdout 经管道时也无缓冲：默认块缓冲会让日志迟迟不出现，无法逐行转发。
	EnvPythonUnbuffered = "PYTHONUNBUFFERED"
	// EnvPythonUTF8 强制解释器使用 UTF-8 模式，避免宿主区域设置影响日志编码。
	EnvPythonUTF8 = "PYTHONUTF8"
	// EnvPythonDontWriteBytecode 禁止解释器往源码目录的 __pycache__ 写字节码缓存：安装目录因此可以保持只读，
	// 已签名、公证的 macOS .app 包也不会因运行期写文件而破坏代码签名的封印。
	EnvPythonDontWriteBytecode = "PYTHONDONTWRITEBYTECODE"
)

// interpreterEnv 是 [InterpreterEnv] 强制设置的变量；顺序固定，便于测试与排错。
var interpreterEnv = [...][2]string{
	{EnvPythonUnbuffered, "1"},
	{EnvPythonUTF8, "1"},
	{EnvPythonDontWriteBytecode, "1"},
}

// InterpreterEnv 返回拉起插件 Python 解释器进程要用的环境变量：base 里已有的同名变量（不区分大小写，
// Windows 的环境变量名不区分大小写，重复项取哪一个是歧义的）先被剔除——宿主环境里即使设了
// PYTHONDONTWRITEBYTECODE=0 也不能让它生效——再追加固定值。不修改 base。
func InterpreterEnv(base []string) []string {
	out := make([]string, 0, len(base)+len(interpreterEnv))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if !isInterpreterEnvName(name) {
			out = append(out, kv)
		}
	}
	for _, e := range interpreterEnv {
		out = append(out, e[0]+"="+e[1])
	}
	return out
}

func isInterpreterEnvName(name string) bool {
	for _, e := range interpreterEnv {
		if strings.EqualFold(name, e[0]) {
			return true
		}
	}
	return false
}
