# jsonpath

Go 语言实现的 JSONPath 查询库，遵循 [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535)。JSON 的解码与编码使用 Go 1.27 标准库的 `encoding/json/jsontext`。

## 核心特性：流式解析

本库的主要特点是流式执行：`Stream` / `StreamDecoder` 直接在 `jsontext` 的 token 流上执行查询，逐 token 读取并判断，边读取边输出结果。查询既不构建整棵语法树，也不要求文档预先载入内存——内存占用仅与命中的结果及必要的暂存有关，与文档大小无关。

常见的 JSONPath 实现中，gjson、sonic 的「惰性」扫描虽不构建树，但要求整份文档已在内存（结果为其 buffer 的切片）；ojg、theory/jsonpath、ajson、PaesslerAG 则需先将文档解码为树。本库是 Go 生态中少数能够在 `io.Reader` 上直接执行完整 RFC 9535 查询、且内存不随文档大小增长的实现，可用于大于内存的日志文件、NDJSON 流或 `http.Response.Body`。

## 环境要求

- Go 1.27+（`encoding/json/jsontext` 与 `encoding/json/v2` 自 Go 1.27 起为标准库正式包）

## 快速开始：流式查询

`Stream` 接受 `io.Reader`，返回 `iter.Seq2[Node, error]`，在找到每个节点时立即产出，顺序与 `Query` 一致：

```go
data := []byte(`{"store":{"book":[
  {"author":"Nigel Rees","title":"Sayings of the Century","price":8.95},
  {"author":"Evelyn Waugh","title":"Sword of Honour","price":12.99},
  {"author":"Herman Melville","title":"Moby Dick","price":8.99},
  {"author":"J. R. R. Tolkien","title":"The Lord of the Rings","price":22.99}
]}}`)

p, err := jsonpath.Parse(`$.store.book[?@.price < 10 && match(@.author, '.*Rees')].title`)
if err != nil { /* *jsonpath.SyntaxError */ }

for n, err := range p.Stream(bytes.NewReader(data)) { // 实际可直接传入 *os.File、http.Response.Body
    if err != nil { /* JSON 解析错误；可能已输出部分结果，错误最后返回 */ }
    fmt.Println(n.NormalizedPath(), n.Pointer(), n.Value) // 规范化路径、JSON Pointer、值
}
```

输出：

```text
$['store']['book'][0]['title'] /store/book/0/title "Sayings of the Century"
```

`Moby Dick` 的价格低于 10，但作者不匹配 `.*Rees`，故未被选中。

只需值、不需路径时改用 `StreamValues`，不再为每个结果构建 location：

```go
for v, err := range p.StreamValues(f) {
    if err != nil { return err }
    fmt.Println(v) // v 为 *jsonpath.Value
}
```

NDJSON 流或多个连续值，用 `StreamDecoder` 从同一个 `jsontext.Decoder` 逐值读取：

```go
p := jsonpath.MustParse(`$.user.name`)
r := strings.NewReader(`{"user":{"name":"alice"}}
{"user":{"name":"bob"}}
{"other":1}
`)

dec := jsontext.NewDecoder(r)
for dec.PeekKind() != jsontext.KindInvalid {
    for n, err := range p.StreamDecoder(dec) { // 提前 break 也会读完当前值，dec 可继续使用
        if err != nil { return err }
        fmt.Println(n.NormalizedPath(), n.Value)
    }
}
```

输出（路径相对于每个文档；第三行无 `user`，不产生结果）：

```text
$['user']['name'] "alice"
$['user']['name'] "bob"
```

## 流式执行语义

流式查询将查询拆分为「可流式执行的前缀段」和「在内存中执行的剩余段」。前缀段直接作用于 token 流：不匹配的值用 `SkipValue` 跳过，从不物化；前缀结束后，选中的值解码为 `*Value`，剩余段在其上求值。

`Path.StreamPrefix()` 返回两个数：流式执行的前缀段数与总段数。两数相等仅表示文档不会被整体解析，并不保证内存只与结果有关——多选择器先命中的值会完整解码并暂存，负索引 / 负边界的窗口元素同样占用内存，其后的段在内存中执行。例如 `$['z','big'].a[0].id` 仅有一个结果、前缀也为满，但若文档中 `big` 位于 `z` 之前，整个 `big` 都会被读入内存。各段的处理方式如下：

| 段 | 处理方式 |
| --- | --- |
| `.name`、`['name']`、`*`、索引 `[3]`、多选择器 `[0,1]` `['b','a']` `[-1,0]` | 流式执行，不匹配的部分直接跳过；多选择器按选择器顺序输出，先命中但顺序靠后的值完整解码并暂存，轮到时输出 |
| 正步长切片 `[1:10:2]`、`[-3:]`、`[:-1]`、`[1:-1:2]` | 流式执行；负边界需数组长度，故只保留边界可触及的一段元素（窗口）。负 start 的窗口仅存元素原始文本，数组读完后只解码选中的元素；负 end 的窗口大多为结果，按解码后的值保存 |
| 负索引 `[-1]` | 与负 start 相同：以原始文本保留数组末尾与索引大小相当的一段，最后仅解码选中的元素 |
| 过滤器 `[?...]`（只引用 `@`） | 流式遍历候选，每次仅解析当前元素；仅解码过滤器与后续段按名字引用的成员，其余跳过（`..`、`*`、切片、整体引用 `@`，或过滤器为最后一段时，退化为解析整个候选） |
| `..`、负步长切片 `[::-1]`、与通配 / 切片 / 过滤器混用的多选择器 | 仅将当前子树解析到内存，再执行剩余段 |
| 过滤器中引用 `$` | 整个文档解析到内存执行 |

收益主要来自「前缀段可流式跳过」的场景（如 `$.a.b[*].c`、`$[0].name`、`$['b','a'].c`）。过滤器逐个解析候选元素，`..` 之后的部分将子树解析到内存，这两类查询的收益仅是「不解析无关的兄弟节点」，低于纯投影。负索引与负边界需读完整个数组才能确定结果，无法提前结束；其内存取决于窗口大小与窗口内元素大小，与数组长度无关。

与其他实现对比：

| | 本库 `Stream` | gjson | ojg / theory / ajson / PaesslerAG |
| --- | --- | --- | --- |
| 输入 | `io.Reader`，边读边查 | 整份 `[]byte` / `string` 须在内存 | 需先解码成树 |
| 额外内存 | O(命中的结果 + 暂存的值) | O(1)（结果别名原 buffer） | O(整份文档) |
| 可处理大于内存的文档 | 是 | 否 | 否 |
| 完整 RFC 9535 语法 | 是 | 否（自有语法，无 `$..`） | 是 |
| 每条结果带 NormalizedPath / Pointer | 是（`StreamValues` 可关闭） | 否（仅字节偏移 `Index`） | 不全是 |
| 提前结束并停止读取 | 是 | 是（但文档已在内存） | 否（文档已读完） |

## 文档已在内存：非流式 API

文档已解码为 `*Value` 时，用以下 API：

```go
root, err := jsonpath.ParseJSON(data) // 解码一次，可反复查询
nodes := p.Query(root)                 // 含 NormalizedPath / Pointer
vals  := p.QueryValues(root)           // 仅值，不追踪 location，开销更低
```

`QueryJSON` 直接作用于 `[]byte`，自动选择实现：首段可流式执行时走流式路径（不构建整棵树），否则先 `ParseJSON`；结果与错误同「先 `ParseJSON` 再 `Query`」一致，但需等整份文档校验完才返回。同一文档需查询多次时应先 `ParseJSON` 再反复查询，`Stream` 会重新读一遍。

| 场景 | 推荐用法 | 说明 |
| --- | --- | --- |
| 只需值、不需路径 | `QueryValues` / `StreamValues` | 不追踪 location，比 `Query` 快约 3×，分配从百余次降到二十余次 |
| 只需一个结果 | `QueryOne` / `QueryFirst` | 命中即停，不遍历整份文档 |
| 需要 NormalizedPath / Pointer | `Query` / `Stream` | location 按块分配，开销不随结果数线性增长 |
| 路径仅由名字与非负索引组成 | `Query` | 路径在解析期算好，选中时不分配 location，仅一次结果切片分配 |
| 循环中反复查询同一文档 | `QueryInto(v, buf[:0])` | 复用 `NodeList` 缓冲，省去结果增长与复制（比 `Query` 快约 1/3、少 40% 内存） |
| 大文档、只关心少量字段 | `Stream(r)` | 不构建整棵 `Value` 树，内存与文档大小无关 |
| 大文档且不需路径 | `StreamValues(r)` | 不追踪 location，分配与耗时略低 |
| 结果需解码进结构体或原样转发 | `QueryJSONRaw` / `StreamRaw` | 返回结果的 JSON 文本，不构建 `*Value` |

## 只要原始 JSON 文本

RFC 9535 只规定选中哪些节点，不规定结果交付形式（§2.1.2）。若结果最终要解码进结构体或原样转发，用 `QueryJSONRaw` / `StreamRaw` / `StreamDecoderRaw`：它们返回每个结果的 JSON 文本（`jsontext.Value`），最后一段选中的值像被跳过的值一样直接读过去，从不构建 `*Value`。

```go
vals, err := p.QueryJSONRaw(data)   // 直接到达的结果是 data 的子切片：使用期间勿修改 data
for _, v := range vals {
    var b Book
    if err := json.Unmarshal(v, &b); err != nil { return err }
}

for raw, err := range p.StreamRaw(f) { // raw 仅在本次迭代内有效，需保留时 bytes.Clone
    if err != nil { return err }
    fmt.Println(string(raw))
}
```

- 结果与顺序同 `QueryValues` / `StreamValues`。流直接到达的结果为输入原文（不含前后空白）；在内存中执行的段选出的结果已解码，输出其紧凑编码（`AppendJSON`），两者表示同一个 JSON 值。
- 最后一段为过滤器时，候选先作为原文读出（仅做一次字节扫描校验），再从这段已校验原文中按字节取出过滤器用到的成员，其余成员按字节跳过，结果仍为候选原文。

## 自定义函数扩展

```go
p := jsonpath.NewParser() // 零值 jsonpath.Parser{} 亦可直接使用
p.Register(&jsonpath.Function{
    Name: "upper", Params: []jsonpath.Type{jsonpath.ValueType}, Result: jsonpath.ValueType,
    Call: func(args []any) any {
        v, _ := args[0].(*jsonpath.Value)
        if v.Kind() != jsontext.KindString { return nil } // Nothing
        return jsonpath.String(strings.ToUpper(v.Text()))
    },
})
path, _ := p.Parse(`$[?upper(@.name) == 'BOB']`)

for n, err := range path.Stream(bytes.NewReader([]byte(`[{"name":"alice"},{"name":"bob"},{"name":42}]`))) {
    if err != nil { return err }
    fmt.Println(n.NormalizedPath(), n.Value)
}
```

输出：

```text
$[1] {"name":"bob"}
```

`{"name":42}` 的 `name` 非字符串，`upper()` 返回 Nothing，比较结果为假，既不报错也不被选中。

`Register` 会复制传入的 `Function`。`Call` 的返回值必须与 `Result` 声明类型一致（`ValueType` 返回 `*Value`、`LogicalType` 返回 `bool`、`NodesType` 返回 `NodeList`；`ValueType` 与 `NodesType` 亦可返回 `nil`），否则 panic 并给出明确信息。

`*jsonpath.Value` 实现了 `encoding/json` 与 `encoding/json/v2` 的序列化接口（`MarshalJSONTo` / `UnmarshalJSONFrom`）。对象成员保持原始顺序，数字保留原始文本。`Value` 不可变：`Array`、`Object` 会复制传入的切片，反序列化只能写入零值 `Value`（否则返回 `ErrNotZeroValue`）。任意 Go 值可用 `jsonpath.ValueOf(x)` 转为 `*Value`；只需值时用 `QueryValues`（约快 2~4×）；只需一个结果时 `QueryOne` 要求结果恰好一个（否则返回 `ErrNoMatch` 或 `ErrMultipleMatches`），`QueryFirst` 返回第一个结果。

## 性能

解码几乎总是主要开销：2.25 MiB、20000 个对象的文档，`ParseJSON` 约 22 ms（338160 allocs），单次查询仅 0.7~2.1 ms。以下实测来自 `go test -bench`（见 `bench_test.go`），只计查询、文档已解析：

```text
$.items[*].id   Query 2.1 ms / 111 allocs / 3.7 MB  →  QueryValues 0.7 ms / 21 allocs / 761 KB
                QueryInto（复用缓冲）1.35 ms / 90 allocs / 2.2 MB
```

NormalizedPath / Pointer 并非零开销：20000 个结果全部取 `NormalizedPath()` 需 1.6 ms / 20000 allocs，取 `Pointer()` 需 1.5 ms / 20000 allocs（每条路径一次字符串分配，此即下限；名字无需转义时走字节拷贝快路径）。

含下探段（`$..`）的查询只按**结果的路径**建 location，不按访问到的节点建：

```text
$..[?@.price == 99].id   200 个结果：Query 5.8 ms / 25 allocs / 35 KB    （QueryValues 4.6 ms / 9 allocs / 4.5 KB）
$..id                    40000 个结果：Query 7.4 ms / 196 allocs / 7.7 MB
$..*                     180003 个结果：Query 17 ms / 514 allocs / 27 MB
```

无下探段的查询仍按访问到的节点建 location，分配与耗时不受影响。

流式收益（`BenchmarkFilter`，取 `$.items[?@.price == 99].id`）：先 `ParseJSON` 再 `Query` 需 22 ms / 10.9 MB，`Stream` 仅 13 ms / 3.5 MB，且随文档增大进一步拉大。以 236 KB、2000 个对象（每个 6 个成员）为例，`$.store.book[?@.category == 'fiction'].title` 走 `Stream` 为 2.11 ms / 0.57 MB，优于先 `ParseJSON` 再查询的 2.39 ms / 1.13 MB：每个候选仅解码 `category` 与 `title` 两个成员，`author`、`isbn`、`tags` 等直接用 `SkipValue` 跳过。当过滤器为最后一段（结果为候选本身，如 `$.store.book[?@.price < 10]`）时，候选须完整解码，此时 `Stream` 与整树解析大致持平。

原始文本路径（`BenchmarkRaw`）：

```text
$.items[*]                QueryJSON 13.0 ms / 13.8 万 allocs  →  QueryJSONRaw 5.6 ms / 43 allocs
                          StreamValues 12.8 ms / 3.4 MB       →  StreamRaw 5.9 ms / 9.6 KB
$.skip（单个大数组）       QueryJSON 15.5 ms / 7.2 MB          →  QueryJSONRaw 3.9 ms / 1.5 KB
$.skip[?@.id < 10000]     QueryJSON 16.4 ms / 7.5 MB          →  QueryJSONRaw 13.4 ms / 3.3 MB
```

## 测试

```powershell
go test ./...
go test -race ./...   # 需要 cgo
```

`testdata/cts.json` 来自官方 [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)，当前全部用例均通过。

## 与规范不同的地方

- I-Regexp 中字符类外的 `^` 与 `$` 按锚点处理，与 CTS 及主流实现一致。
- 字符类内的 `\p{Cn}` 不受支持；字符类内的 `\p{C}` 不匹配未分配码位。原因是 Go 的 `unicode` 包没有 Cn 表。
- 过滤表达式最多嵌套 1000 层（括号、过滤器里的 `@[?...]`、函数参数各算一层），超过时 `Parse` 返回 `*SyntaxError`。RFC 未规定上限；不设上限时恶意查询可能耗尽栈，导致进程崩溃。
