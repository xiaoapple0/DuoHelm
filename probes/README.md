# probes/ 探针约定

`probes/` 放技术可行性探针：为验证某个技术选型而写的一次性小程序（例如某个依赖库在三平台上是否可用）。
探针不是产品代码，永远不会被生产构建、CI 或发布物带上。本页是约定，由 `kernel/archtest` 里的守卫测试机械强制。

## 目录与模块

- 每个探针是一个独立 Go 模块：`probes/<名称>/go.mod`，模块路径必须是 `github.com/xiaoapple0/duohelm/probes/<名称>`。
- `probes/` 根目录下不能直接放 `.go` 文件或 `go.mod`（没有 `go.mod` 的 `.go` 文件会并入根模块）；探针代码只放在 `probes/<名称>/` 里。
- 探针**不加入 `go.work`**（根目录或任何子目录的 `go.work` 都不得 `use` 或 `replace` 到 `probes/`，相对路径按 `go.work` 所在目录解析）。
- 根模块不得 `require` / `replace` 任何探针；`kernel`、`gateway`、`gen`、根 `internal` 不得依赖 `probes/...`（规则 R4）。
- 因为有自己的 `go.mod`，根目录的 `./...`、`go vet`、`golangci-lint` 都不会扫描探针；探针要在自己的目录里单独运行。
- 根 `.gitattributes` 里的 `probes/ export-ignore` 让 `git archive` 与 GitHub 源码包排除整个 `probes/`。
  最终发布产物的清单是否选入 `probes/`，到 M4 对真实产物验收。

## 每个探针必须有 README.md

`probes/<名称>/README.md` 必须有下面三个二级标题，且每个小节有内容（规则 R5）。模板：

````markdown
# <名称>

一句话说明这个探针要回答什么问题。

## 运行方法

在 `probes/<名称>/` 下手动运行的完整命令与前置条件。

## 通过标准

什么结果算通过、什么算不通过（写成可判断的条件，不要写“看起来正常”）。

## 实测结论

在哪个平台与版本上实测得到的结果；还没实测就写“尚未实测”。
````

## 例外规则

探针与产品代码的区别如下，写探针时必须遵守：

- **手动运行**：不接入 CI，不进入任何发布产物。
- **不使用凭证**：不读取、不写入真实的 API Key、令牌或账号。
- **钥匙串条目**：需要真实的系统钥匙串时，条目名必须以 `duohelm-probe` 为前缀，并在探针结束时清理干净。

## 新建探针

```sh
mkdir probes/<名称>
cd probes/<名称>
go mod init github.com/xiaoapple0/duohelm/probes/<名称>
```

然后按上面的模板写 `README.md`，再写代码。提交前运行 `go test ./kernel/archtest/...`（或仓库的完整测试）确认约定没有被破坏。
