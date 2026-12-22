package apistate

// ExitDataDirLocked 是 `duohelm daemon` 因数据目录已被另一个实例占用而拒绝启动时的进程退出码。
// 拉起 daemon 的同机程序（桌面外壳）据此区分“别的实例正持有数据目录，等它就绪即可”与“daemon 自己启动失败”。
// 它是跨进程契约，不得改值，也不得用于其他失败；其余退出码见 kernel/cli 的 ExitCode。
const ExitDataDirLocked = 4
