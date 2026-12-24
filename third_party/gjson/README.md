# gjson（ccLoad 补丁版）

来源：`github.com/tidwall/gjson` v1.22.0，由根目录 `go.mod` 的 `replace` 引用，`sjson` 也随之使用这一份。

上游逐字节扫描字符串，请求体含大段 base64 图片时，每次取字段都要付出整份正文的扫描成本。补丁只改 `gjson.go`（`gjson_patch_test.go` 是补丁的差分测试），解析结果与上游一致：

- `closingQuote`：用 `strings.IndexByte` 跳到结束引号，供 `squash`、`tostr`、`parseString`、`parseSquash` 使用。
- `plainStringBytes`：`validstring` 每次跳过 8 个普通字节。

升级时用新版 `gjson.go`、`go.mod`、`go.sum`、`LICENSE` 覆盖，重新加入上述两处（搜索 `ccLoad patch`），先运行本目录的 `go test ./...`，再在临时目录用该版本自带的 `gjson_test.go` 验证。上游提供等效优化后，删除本目录和 `replace`。
