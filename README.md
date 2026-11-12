# jsonpath

[![Go Reference](https://pkg.go.dev/badge/github.com/jiangwei2514/jsonpath.svg)](https://pkg.go.dev/github.com/jiangwei2514/jsonpath)
[![Go Version](https://img.shields.io/badge/go-1.27%2B-00ADD8?logo=go)](https://go.dev/)
[![RFC 9535](https://img.shields.io/badge/RFC-9535-blue)](https://www.rfc-editor.org/rfc/rfc9535)
[![CTS](https://img.shields.io/badge/CTS-passing-brightgreen)](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)

一个遵循 [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535) 的 Go JSONPath 库，支持**在 `io.Reader` 上流式执行查询**。

```go
p := jsonpath.MustParse(`$.store.book[?@.price < 10].title`)

// 直接读取文件 / HTTP Body，边读边输出，内存不随文档大小增长
for n, err := range p.Stream(f) {
    if err != nil { return err }
    fmt.Println(n.NormalizedPath(), n.Value)
}
```

## 特性

- **完整的 RFC 9535**：名称、通配符、索引、切片、过滤器选择器，子节点与后代（`..`）段，逻辑 / 比较运算，`length()`、`count()`、`match()`、`search()`、`value()` 函数及其类型系统。通过官方 [Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite) 的全部用例。
- **流式执行**：`Stream` / `StreamDecoder` 直接作用于 `encoding/json/jsontext` 的 token 流，无关内容直接跳过，不构建整棵语法树，可处理大于内存的日志、NDJSON 与 `http.Response.Body`。
- **每个结果都带位置信息**：规范化路径（Normalized Path，RFC 9535 §2.7）与 JSON Pointer（RFC 6901）。
- **保真的值模型**：`*Value` 不可变，保留对象成员顺序与数字原始文本，并实现 `encoding/json/v2` 的序列化接口。
- **原始文本输出**：`QueryJSONRaw` / `StreamRaw` 直接返回结果的 JSON 文本，可零拷贝转发或解码进结构体。
- **可扩展**：通过 `Parser.Register` 注册自定义函数。
- **I-Regexp**：`match()` / `search()` 使用 [RFC 9485](https://www.rfc-editor.org/rfc/rfc9485) I-Regexp，并转换为 Go `regexp` 语法。

## 安装

要求 Go 1.27+（`encoding/json/jsontext` 与 `encoding/json/v2` 自 Go 1.27 起为标准库正式包）。

```bash
go get github.com/jiangwei2514/jsonpath
```

## 快速开始

### 查询内存中的 JSON

```go
package main

import (
    "fmt"

    "github.com/jiangwei2514/jsonpath"
)

func main() {
    data := []byte(`{"store":{"book":[
        {"title":"Sayings of the Century","price":8.95},
        {"title":"Sword of Honour","price":12.99},
        {"title":"Moby Dick","price":8.99}
    ]}}`)

    p := jsonpath.MustParse(`$.store.book[?@.price < 10].title`)
    nodes, err := p.QueryJSON(data)
    if err != nil {
        panic(err)
    }
    for _, n := range nodes {
        fmt.Println(n.NormalizedPath(), n.Value)
    }
}
```

```text
$['store']['book'][0]['title'] "Sayings of the Century"
$['store']['book'][2]['title'] "Moby Dick"
```

### 流式查询

`Stream` 接受 `io.Reader`，返回 `iter.Seq2[Node, error]`，每找到一个节点就立即产出，顺序与 `Query` 一致。

```go
p, err := jsonpath.Parse(`$.store.book[?@.price < 10 && match(@.author, '.*Rees')].title`)
if err != nil { /* *jsonpath.SyntaxError */ }

for n, err := range p.Stream(r) { // r 可以是 *os.File、http.Response.Body 等
    if err != nil { /* JSON 解析错误；此前可能已产出部分结果 */ }
    fmt.Println(n.NormalizedPath(), n.Pointer(), n.Value)
}
```

只需要值、不需要路径时，使用 `StreamValues`，省去为每个结果构建 location 的开销：

```go
for v, err := range p.StreamValues(f) {
    if err != nil { return err }
    fmt.Println(v) // *jsonpath.Value
}
```

处理 NDJSON 或多个连续的 JSON 值时，用 `StreamDecoder` 从同一个 `jsontext.Decoder` 逐值读取：

```go
p := jsonpath.MustParse(`$.user.name`)
dec := jsontext.NewDecoder(strings.NewReader(`{"user":{"name":"alice"}}
{"user":{"name":"bob"}}
{"other":1}
`))

for dec.PeekKind() != jsontext.KindInvalid {
    for n, err := range p.StreamDecoder(dec) { // 提前 break 也会读完当前值，dec 可继续使用
        if err != nil { return err }
        fmt.Println(n.NormalizedPath(), n.Value)
    }
}
```

```text
$['user']['name'] "alice"
$['user']['name'] "bob"
```

## API 概览

| 场景 | 推荐 API | 说明 |
| --- | --- | --- |
| 文档已在内存，需要重复查询 | `ParseJSON` + `Query` | 解码一次，反复查询 |
| 只需值、不需路径 | `QueryValues` / `StreamValues` | 不追踪 location，更快、分配更少 |
| 只需一个结果 | `QueryOne` / `QueryFirst` | 命中即停；`QueryOne` 要求结果恰好一个，否则返回 `ErrNoMatch` / `ErrMultipleMatches` |
| 循环中反复查询 | `QueryInto(v, buf[:0])` | 复用 `NodeList` 缓冲 |
| 直接查询 `[]byte` | `QueryJSON` | 首段可流式执行时走流式路径，否则先 `ParseJSON` |
| 大文档、只关心少量字段 | `Stream(r)` | 不构建整棵 `Value` 树 |
| 结果要解码进结构体或原样转发 | `QueryJSONRaw` / `StreamRaw` | 返回 JSON 文本，不构建 `*Value` |
| 多个连续值 / NDJSON | `StreamDecoder` / `StreamDecoderRaw` | 共用同一个 `jsontext.Decoder` |

完整文档见 [pkg.go.dev](https://pkg.go.dev/github.com/jiangwei2514/jsonpath)。

### 原始 JSON 文本

RFC 9535 只规定选中哪些节点，不规定结果的交付形式（§2.1.2）。若结果最终要解码进结构体或原样转发，使用 `*Raw` 系列 API：

```go
vals, err := p.QueryJSONRaw(data) // 直接到达的结果是 data 的子切片：使用期间勿修改 data
for _, v := range vals {
    var b Book
    if err := json.Unmarshal(v, &b); err != nil { return err }
}

for raw, err := range p.StreamRaw(f) { // raw 仅在本次迭代内有效，需保留时 bytes.Clone
    if err != nil { return err }
    fmt.Println(string(raw))
}
```

- 结果与顺序同 `QueryValues` / `StreamValues`。
- 流直接到达的结果为输入原文（不含前后空白）；在内存中执行的段选出的结果输出其紧凑编码，两者表示同一个 JSON 值。

### 自定义函数

```go
p := jsonpath.NewParser()
p.Register(&jsonpath.Function{
    Name:   "upper",
    Params: []jsonpath.Type{jsonpath.ValueType},
    Result: jsonpath.ValueType,
    Call: func(args []any) any {
        v, _ := args[0].(*jsonpath.Value)
        s, ok := v.As[string]()
        if !ok { return nil } // Nothing
        return jsonpath.String(strings.ToUpper(s))
    },
})

path, _ := p.Parse(`$[?upper(@.name) == 'BOB']`)
for n, err := range path.Stream(strings.NewReader(`[{"name":"alice"},{"name":"bob"},{"name":42}]`)) {
    if err != nil { return err }
    fmt.Println(n.NormalizedPath(), n.Value)
}
```

```text
$[1] {"name":"bob"}
```

`Call` 的返回值必须与 `Result` 声明的类型一致（`ValueType` 返回 `*Value`，`LogicalType` 返回 `bool`，`NodesType` 返回 `NodeList`；`ValueType` 与 `NodesType` 亦可返回 `nil`），否则会 panic 并给出明确信息。`Register` 会复制传入的 `Function`。

### Value 模型

`*jsonpath.Value` 是不可变的 JSON 值：

- 保留对象成员的原始顺序与数字的原始文本。
- 实现 `encoding/json/v2` 的 `MarshalJSONTo` / `UnmarshalJSONFrom`；反序列化只能写入零值 `Value`，否则返回 `ErrNotZeroValue`。
- `Array`、`Object` 会复制传入的切片；任意 Go 值可用 `jsonpath.ValueOf(x)` 转换。

## 流式执行详解

流式查询把查询拆成「可流式执行的前缀段」和「在内存中执行的剩余段」。前缀段直接作用于 token 流：不匹配的值用 `SkipValue` 跳过，从不物化；前缀结束后，选中的值解码为 `*Value`，剩余段在其上求值。

`Path.StreamPrefix()` 返回流式执行的前缀段数与总段数。两数相等仅表示文档不会被整体解析，并不保证内存只与结果有关：多选择器中先命中的值会完整解码并暂存，负索引 / 负边界的窗口元素同样占用内存。各段的处理方式如下：

| 段 | 处理方式 |
| --- | --- |
| `.name`、`['name']`、`*`、索引 `[3]`、多选择器 `[0,1]` `['b','a']` `[-1,0]` | 流式执行，不匹配的部分直接跳过；多选择器按选择器顺序输出，先命中但顺序靠后的值完整解码并暂存，轮到时输出 |
| 正步长切片 `[1:10:2]`、`[-3:]`、`[:-1]`、`[1:-1:2]` | 流式执行；负边界需要数组长度，故只保留边界可触及的一段元素（窗口）。负 start 的窗口仅存元素原始文本，数组读完后只解码选中的元素；负 end 的窗口大多为结果，按解码后的值保存 |
| 负索引 `[-1]` | 与负 start 相同：以原始文本保留数组末尾的一段，最后仅解码选中的元素 |
| 过滤器 `[?...]`（只引用 `@`） | 流式遍历候选，每次仅解析当前元素；仅解码过滤器与后续段按名字引用的成员，其余跳过（遇到 `..`、`*`、切片、整体引用 `@`，或过滤器为最后一段时，退化为解析整个候选） |
| `..`、负步长切片 `[::-1]`、与通配 / 切片 / 过滤器混用的多选择器 | 仅将当前子树解析到内存，再执行剩余段 |
| 过滤器中引用 `$` | 整个文档解析到内存执行 |

收益主要来自前缀段可流式跳过的场景（如 `$.a.b[*].c`、`$[0].name`、`$['b','a'].c`）。过滤器逐个解析候选元素，`..` 之后的部分将子树解析到内存，这两类查询的收益仅是「不解析无关的兄弟节点」，低于纯投影。负索引与负边界需要读完整个数组才能确定结果，无法提前结束；其内存取决于窗口大小与窗口内元素大小，与数组长度无关。

### 与其他实现的对比

| | 本库 `Stream` | gjson | ojg / theory / ajson / PaesslerAG |
| --- | --- | --- | --- |
| 输入 | `io.Reader`，边读边查 | 整份 `[]byte` / `string` 须在内存 | 需先解码成树 |
| 额外内存 | O(命中的结果 + 暂存的值) | O(1)（结果别名原 buffer） | O(整份文档) |
| 可处理大于内存的文档 | 是 | 否 | 否 |
| 完整 RFC 9535 语法 | 是 | 否（自有语法，无 `$..`） | 是 |
| 每条结果带 NormalizedPath / Pointer | 是（`StreamValues` 可关闭） | 否（仅字节偏移 `Index`） | 不全是 |
| 提前结束并停止读取 | 是 | 是（但文档已在内存） | 否（文档已读完） |

## 性能

解码几乎总是主要开销：2.25 MiB、20000 个对象的文档，`ParseJSON` 约 22 ms，单次查询仅 0.7~2.1 ms。以下数据来自 `go test -bench`（见 `bench_test.go`），只计查询耗时、文档已解析：

```text
$.items[*].id   Query 2.1 ms / 111 allocs / 3.7 MB  →  QueryValues 0.7 ms / 21 allocs / 761 KB
                QueryInto（复用缓冲）1.35 ms / 90 allocs / 2.2 MB
```

流式收益（`BenchmarkFilter`，查询 `$.items[?@.price == 99].id`）：先 `ParseJSON` 再 `Query` 需 22 ms / 10.9 MB，`Stream` 仅 13 ms / 3.5 MB，且随文档增大差距进一步拉大。

原始文本路径（`BenchmarkRaw`）：

```text
$.items[*]                QueryJSON 13.0 ms / 13.8 万 allocs  →  QueryJSONRaw 5.6 ms / 43 allocs
                          StreamValues 12.8 ms / 3.4 MB       →  StreamRaw 5.9 ms / 9.6 KB
$.skip（单个大数组）       QueryJSON 15.5 ms / 7.2 MB          →  QueryJSONRaw 3.9 ms / 1.5 KB
```

基准结果因硬件而异，请在自己的环境中运行 `go test -bench . -benchmem` 复现。

## 与规范的差异

- I-Regexp 中字符类外的 `^` 与 `$` 按锚点处理，与 CTS 及主流实现一致。
- 字符类内的 `\p{Cn}` 不受支持；字符类内的 `\p{C}` 不匹配未分配码位。原因是 Go 的 `unicode` 包没有 Cn 表。
- 过滤表达式最多嵌套 1000 层（括号、过滤器里的 `@[?...]`、函数参数各算一层），超过时 `Parse` 返回 `*SyntaxError`。RFC 未规定上限；不设上限时恶意查询可能耗尽栈，导致进程崩溃。

## 测试

```bash
go test ./...
go test -race ./...            # 需要 cgo
go test -bench . -benchmem     # 基准测试
```

`testdata/cts.json` 来自官方 [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)，当前全部用例均通过。

## 贡献

欢迎提交 Issue 与 Pull Request：

1. 发现 Bug 或规范不一致时，请附上最小复现（查询、输入文档、期望与实际结果）。
2. 提交 PR 前请运行 `go vet ./...` 与 `go test ./...`，新增行为请附带测试。
3. 涉及性能的改动请附上 `go test -bench` 的前后对比。

## 参考

- [RFC 9535: JSONPath: Query Expressions for JSON](https://www.rfc-editor.org/rfc/rfc9535)
- [RFC 9485: I-Regexp: An Interoperable Regular Expression Format](https://www.rfc-editor.org/rfc/rfc9485)
- [RFC 6901: JSON Pointer](https://www.rfc-editor.org/rfc/rfc6901)
- [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)
