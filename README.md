# jsonpath

一个 Go 语言的 JSONPath 实现，遵循 [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535)。JSON 的解码和编码都使用 Go 1.27 标准库中的 `encoding/json/jsontext`。

它和别的实现最不一样的地方是**流式执行**：`Stream` / `StreamDecoder` 直接在 `jsontext` 的 token 流上执行查询，读一个 token、判一个 token，边读边出结果。既不构建整棵树，也不要求文档已经在内存里——内存只与命中的结果有关，与文档大小无关。

据我们了解，Go 生态里还没有第二个 JSONPath 实现能做到这一点：gjson / sonic 的「惰性」扫描只是不建树，前提是整份文档已经在内存（结果是原 buffer 的切片）；ojg、theory/jsonpath、ajson、PaesslerAG 则都要求先把文档解码成树。所以只有本库能在几个 GB 的日志文件、NDJSON 流或 `http.Response.Body` 上跑完整 RFC 9535 查询，而内存不随文档增长（只有 `..` 这类无法流式执行的段会退化成物化它所在的那棵子树）。见下面的「流式查询（本库独有）」。

## 环境要求

- Go 1.27+（`encoding/json/jsontext` 和 `encoding/json/v2` 自 Go 1.27 起已是正式标准库包，无需设置 `GOEXPERIMENT`）

## 用法

```go
data := []byte(`{"store":{"book":[
  {"author":"Nigel Rees","title":"Sayings of the Century","price":8.95},
  {"author":"Evelyn Waugh","title":"Sword of Honour","price":12.99},
  {"author":"Herman Melville","title":"Moby Dick","price":8.99},
  {"author":"J. R. R. Tolkien","title":"The Lord of the Rings","price":22.99}
]}}`)

p, err := jsonpath.Parse(`$.store.book[?@.price < 10 && match(@.author, '.*Rees')].title`)
if err != nil { /* *jsonpath.SyntaxError */ }

nodes, err := p.QueryJSON(data)           // 只要值不要路径时用 QueryValues 更快；大文档用 Stream（见「性能与 API 选择」）
if err != nil { /* JSON 解析错误 */ }
for _, n := range nodes {
    fmt.Println(n.NormalizedPath(), n.Pointer(), n.Value) // 规范化路径、JSON Pointer、值
}
```

输出：

```text
$['store']['book'][0]['title'] /store/book/0/title "Sayings of the Century"
```

`Moby Dick` 的价格也低于 10，但作者不匹配 `.*Rees`，所以没有被选中。

自定义函数扩展：

```go
p := jsonpath.NewParser() // 零值 jsonpath.Parser{} 也可直接使用
p.Register(&jsonpath.Function{
    Name: "upper", Params: []jsonpath.Type{jsonpath.ValueType}, Result: jsonpath.ValueType,
    Call: func(args []any) any {
        v, _ := args[0].(*jsonpath.Value)
        if v.Kind() != jsontext.KindString { return nil } // Nothing
        return jsonpath.String(strings.ToUpper(v.Text()))
    },
})
path, _ := p.Parse(`$[?upper(@.name) == 'BOB']`)

nodes, _ := path.QueryJSON([]byte(`[{"name":"alice"},{"name":"bob"},{"name":42}]`))
for _, n := range nodes {
    fmt.Println(n.NormalizedPath(), n.Value)
}
```

输出：

```text
$[1] {"name":"bob"}
```

`{"name":42}` 的 `name` 不是字符串，`upper()` 返回 Nothing，比较结果为假，所以既不会报错，也不会被选中。

`Register` 会复制传入的 `Function`。`Call` 的返回值必须与 `Result` 声明的类型一致（`ValueType` 返回 `*Value`，`LogicalType` 返回 `bool`，`NodesType` 返回 `NodeList`；`ValueType` 和 `NodesType` 也可以直接返回 `nil`），否则会 panic 并给出明确信息。

`*jsonpath.Value` 实现了 `encoding/json` 和 `encoding/json/v2` 的序列化接口（`MarshalJSONTo` 和 `UnmarshalJSONFrom`）。对象成员会保持原始顺序，数字会保留原始文本。`Value` 是不可变的：`Array`、`Object` 会复制传入的切片，反序列化只能写入零值 `Value`（否则返回 `ErrNotZeroValue`）。任意 Go 值可以用 `jsonpath.ValueOf(x)` 转成 `*Value`；只需要值、不需要路径时用 `p.QueryValues(v)`，开销更小（约快 2~4×，见下节）。只需要一个结果时，`p.QueryOne(v)` 要求结果恰好一个（否则返回 `ErrNoMatch` 或 `ErrMultipleMatches`），`p.QueryFirst(v)` 返回第一个结果。

## 性能与 API 选择

解码几乎总是主要开销：2.25 MiB、20000 个对象的文档，`ParseJSON` 约 22 ms（338160 allocs），而一次查询只要 0.7~2.1 ms。所以先选对 API，再谈优化：

| 场景 | 推荐用法 | 说明 |
| --- | --- | --- |
| 只需要值，不需要路径 | `p.QueryValues(v)` | 不追踪 location：比 `Query` 快约 3×，分配从百余次降到二十余次 |
| 只需要一个结果 | `p.QueryOne(v)` / `p.QueryFirst(v)` | 找到就停，不会遍历整个文档 |
| 需要 NormalizedPath / JSON Pointer | `p.Query(v)` | location 按块分配，开销不随结果数线性增长 |
| 路径只由名字和非负索引组成 | `p.Query(v)` | 例如 `$.store.book[0].title`：路径在解析期就算好，选中节点时一次 location 都不分配，只剩一次结果切片分配 |
| 循环里反复查询同一文档 | `p.QueryInto(v, buf[:0])` | 复用 `NodeList` 缓冲，省掉结果的增长与复制（比 `Query` 快约 1/3、少 40% 内存） |
| 文档已在 `[]byte` 中，只查一次 | `p.QueryJSON(data)` | 自动选择实现：首段能流式执行时不构建整棵树（`StreamPrefix` 的 `streamed > 0`），否则先解析；结果与错误都和先 `ParseJSON` 再 `Query` 一致 |
| 大文档，只关心其中少量字段 | `p.Stream(r)` | 不构建整棵 `Value` 树，内存与文档大小无关；其他实现都做不到 |
| 大文档，且不需要路径 | `p.StreamValues(r)` | 不追踪 location，分配与耗时都略低（见「流式查询」） |
| 结果要解码进结构体，或原样转发 | `p.QueryJSONRaw(data)` / `p.StreamRaw(r)` | 返回结果的 JSON 文本，不建 `*Value`；见「只要原始 JSON 文本」 |
| 同一文档想查询多次 | 先 `ParseJSON`，再反复 `QueryValues` | 解码只做一次；此时 `Stream` 反而更慢 |

实测（2.25 MiB、20000 个对象；只算查询，文档已解析；`go test -bench`，见 `bench_test.go`）：

```text
$.items[*].id   Query 2.1 ms / 111 allocs / 3.7 MB  →  QueryValues 0.7 ms / 21 allocs / 761 KB
                QueryInto（复用缓冲）1.35 ms / 90 allocs / 2.2 MB
```

路径不是免费的：20000 个结果全部取 `NormalizedPath()` 要 1.6 ms / 20000 allocs，取 `Pointer()` 要 1.5 ms / 20000 allocs（每条路径一次字符串分配，这是下限；名字不需要转义时走字节拷贝的快路径）。

含下探段（`$..`）的查询只按**结果的路径**建 location，不按访问到的节点建——下探会访问整棵树，但绝大多数节点不产生结果：

```text
$..[?@.price == 99].id   200 个结果：Query 5.8 ms / 25 allocs / 35 KB   （QueryValues 4.6 ms / 9 allocs / 4.5 KB）
$..id                    40000 个结果：Query 7.4 ms / 196 allocs / 7.7 MB（以前 15.1 MB）
$..*                     180003 个结果：Query 17 ms / 514 allocs / 27 MB （以前 33.4 MB）
```

没有下探段的查询仍然按访问到的节点建 location，分配与耗时不受影响。

## 流式查询（本库独有）

`Stream` 和 `StreamDecoder` 直接在 `jsontext` 的 token 流上执行查询，边读边输出结果。结果的值、顺序、路径与 `Query` 完全一致。只要值、不需要路径时用 `StreamValues` / `StreamDecoderValues`：它们不追踪 location，分配与耗时都略低，结果越多、路径越深越明显。

这不是「先把文档读进来，再惰性取值」，而是「读到哪、查到哪」：不需要语法树，也不需要整份文档。`*os.File`、`http.Response.Body`、`io.Pipe` 都能直接用，比内存还大的文档同样能查：

| | 本库 `Stream` | gjson | ojg / theory / ajson / PaesslerAG |
| --- | --- | --- | --- |
| 输入 | `io.Reader`，边读边查 | 整份 `[]byte` / `string` 必须在内存 | 必须先解码成树 |
| 额外内存 | O(命中的结果 + 暂存的值)：多选择器顺序与文档顺序相反时暂存先读到的值，负索引/负边界暂存一个窗口（见下文） | O(1)（结果别名原 buffer） | O(整份文档) |
| 能处理超过内存的文档 | 能 | 不能 | 不能 |
| 完整 RFC 9535 语法 | 是 | 否（自有语法，没有 `$..`） | 是 |
| 每条结果带 NormalizedPath / Pointer | 是（`StreamValues` 可关掉） | 否（只有字节偏移 `Index`） | 不全是 |
| 提前结束并停止读取 | 是 | 是（但文档已在内存） | 否（文档已读完） |

**实测收益**（`BenchmarkFilter`，2.25 MiB、20000 个对象，取 `$.items[?@.price == 99].id`）：先 `ParseJSON` 再 `Query` 需要 22 ms / 10.9 MB，`Stream` 只要 13 ms / 3.5 MB，而且差距随文档变大继续拉大。`QueryJSON` 会自动走同样的流式路径，开销相同，但要求文档已全部在内存中，并且要等整份文档校验完才返回结果。如果同一个文档还要查询多次，则应该先 `ParseJSON` 再反复查询，`Stream` 会重新读一遍。

单个 JSON 文档（例如大文件）。这里沿用上面「用法」中的 `p` 和 `data`，实际使用时可以直接传入 `*os.File`：

```go
for n, err := range p.Stream(bytes.NewReader(data)) {
    if err != nil { return err }   // 前面可能已经输出过部分结果，错误放在最后返回
    fmt.Println(n.NormalizedPath(), n.Value)
}
fmt.Println(p.StreamPrefix())
```

输出（与 `QueryJSON` 的结果一致；`4 4` 表示 4 个段全部流式执行）：

```text
$['store']['book'][0]['title'] "Sayings of the Century"
4 4
```

只要值、不需要路径时换成 `StreamValues`，其余完全一致，只是不再为每条结果建 `location`：

```go
for v, err := range p.StreamValues(f) {
    if err != nil { return err }
    fmt.Println(v) // v 是 *jsonpath.Value
}
```

多个连续文档（NDJSON），或用 Decoder 定位到的某个子值：

```go
p := jsonpath.MustParse(`$.user.name`)
r := strings.NewReader(`{"user":{"name":"alice"}}
{"user":{"name":"bob"}}
{"other":1}
`)

dec := jsontext.NewDecoder(r)
for dec.PeekKind() != jsontext.KindInvalid {
    for n, err := range p.StreamDecoder(dec) { // 提前 break 也会把当前值读完，dec 可以继续使用
        if err != nil { return err }
        fmt.Println(n.NormalizedPath(), n.Value)
    }
}
```

输出（路径相对于每个文档；第三行没有 `user`，不产生结果）：

```text
$['user']['name'] "alice"
$['user']['name'] "bob"
```

哪些部分是流式执行的：

| 段 | 处理方式 |
| --- | --- |
| `.name` `['name']`、`*`、索引 `[3]`、多选择器 `[0,1]` `['b','a']` `[-1,0]` | 流式执行，不匹配的部分直接跳过，不会构建成 `*Value`；多选择器按选择器顺序输出，先命中但顺序在后的值要完整解码并暂存，轮到时才输出 |
| 正步长切片 `[1:10:2]`、`[-3:]`、`[:-1]`、`[1:-1:2]` | 流式执行；负边界要用到数组长度，所以只保留边界能触及的那一段元素（窗口）。负 start（`[-3:]`）的窗口只存元素的原始 JSON 文本，数组读完后只解码选中的元素；负 end（`[:-1]`）的窗口里大多是结果，按解码后的值保存，不在步长上的元素直接跳过 |
| 负索引 `[-1]` | 同负 start：只以原始文本保留数组末尾与索引大小相当的一段元素，最后只解码选中的那个 |
| 过滤器 `[?...]`（只引用 `@`） | 流式遍历候选元素，每次只解析当前这一个元素；候选里只有过滤器和后续段按名字引用到的成员会被解码，其余直接跳过（`..`、`*`、切片、整体引用 `@`，或过滤器是最后一段时，退化为解析整个候选） |
| `..`、负步长切片 `[::-1]`、与通配/切片/过滤器混用的多选择器 | 只把当前子树解析到内存中，再执行剩余的段 |
| 过滤器中引用了 `$` | 整个文档解析到内存中执行 |

`p.StreamPrefix()` 返回两个数：流式执行的前缀段数和总段数。负索引、负边界和多选择器不会让前缀变短，但两个数相等只说明文档不会被整体解析，**不代表内存只与结果有关**：多选择器先读到的值是完整解码后暂存的，窗口里的元素也要占内存（原始文本或解码后的值），它们之后的段在内存中执行。例如 `$['z','big'].a[0].id` 只有一个结果、前缀也是满的，但如果文档里 `big` 在 `z` 前面，整个 `big` 都会被读进内存。

因此收益主要来自「前缀段能流式跳过」的场景（`$.a.b[*].c`、`$[0].name`、`$['b','a'].c` 之类）。`[?...]` 会逐个解析候选元素，`..` 之后的部分会把子树解析到内存，这两类查询的收益只是「不解析无关的兄弟节点」，不要指望和纯投影一样的提升。负索引和负边界需要读完整个数组才能确定结果，得不到提前结束的好处；内存取决于窗口大小和窗口内元素的大小，与数组长度无关。

以 236 KB、2000 个对象（每个 6 个成员）的文档为例，`$.store.book[?@.category == 'fiction'].title` 走 `Stream` 是 2.11 ms / 0.57 MB，比先 `ParseJSON` 再查询的 2.39 ms / 1.13 MB 更快也更省：每个候选只解码 `category` 和 `title` 两个成员，`author`、`isbn`、`tags` 等直接用 `SkipValue` 跳过。当过滤器是最后一段（结果是候选本身，比如 `$.store.book[?@.price < 10]`）时，候选必须完整解码，此时 `Stream` 与整树解析大致持平。

## 只要原始 JSON 文本

RFC 9535 只规定选中哪些节点，不规定结果用什么形式交付（§2.1.2）。如果结果最终要解码进结构体或原样转发，用 `QueryJSONRaw` / `StreamRaw` / `StreamDecoderRaw`：它们返回每个结果的 JSON 文本（`jsontext.Value`），查询最后一段选中的值像被跳过的值一样直接读过去，从不构建 `*Value`。

```go
vals, err := p.QueryJSONRaw(data)   // 直接到达的结果是 data 的子切片：使用期间不要修改 data
for _, v := range vals {
    var b Book
    if err := json.Unmarshal(v, &b); err != nil { return err }
}

for raw, err := range p.StreamRaw(f) { // raw 只在本次迭代内有效，要保留请 bytes.Clone
    if err != nil { return err }
    fmt.Println(string(raw))
}
```

- 结果、顺序与 `QueryValues` / `StreamValues` 相同。流直接到达的结果是输入中的原文（不含前后空白）；在内存中执行的段选出的结果（`..` 之后、多选择器暂存的值、窗口里的值之后的段）已经解码过，输出其紧凑编码（`AppendJSON`），两者表示同一个 JSON 值。
- 最后一段是过滤器时，候选先作为原文读出（解码器只做一遍字节扫描校验），再从这段已校验的原文里按字节取出过滤器用到的成员，其余成员按字节跳过，不再经过 `jsontext.Decoder`；结果仍是候选的原文。

实测（2.25 MiB、20000 个对象，`BenchmarkRaw`）：

```text
$.items[*]                QueryJSON 13.0 ms / 13.8 万 allocs  →  QueryJSONRaw 5.6 ms / 43 allocs
                          StreamValues 12.8 ms / 3.4 MB       →  StreamRaw 5.9 ms / 9.6 KB
  再 Unmarshal 进结构体    QueryJSON+AppendJSON 20.2 ms         →  QueryJSONRaw 12.1 ms
$.skip（单个大数组）       QueryJSON 15.5 ms / 7.2 MB          →  QueryJSONRaw 3.9 ms / 1.5 KB
$.skip[?@.id < 10000]     QueryJSON 16.4 ms / 7.5 MB          →  QueryJSONRaw 13.4 ms / 3.3 MB
                          StreamValues 19.1 ms / 7.0 MB       →  StreamRaw 13.9 ms / 2.3 MB
$.items[?@.price < 50]    QueryJSON 11.7 ms                   →  QueryJSONRaw 11.4 ms
                          StreamValues 13.5 ms                →  StreamRaw 12.3 ms
$.items[?length(@) == 2]  StreamValues 13.2 ms                →  StreamRaw 12.9 ms（过滤器要看整个候选）
```

## 测试

```powershell
go test ./...
go test -race ./...   # 需要 cgo，见下
```

`testdata/cts.json` 来自官方 [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)，当前全部用例都能通过。

## 与规范不同的地方

- I-Regexp 中字符类外的 `^` 和 `$` 会按锚点处理，这与 CTS 和主流实现一致。
- 字符类内的 `\p{Cn}` 不受支持；字符类内的 `\p{C}` 不匹配未分配码位。原因是 Go 的 `unicode` 包没有 Cn 表。
- 过滤表达式最多嵌套 1000 层（括号、过滤器里的 `@[?...]`、函数参数各算一层），超过时 `Parse` 返回 `*SyntaxError`。RFC 没有规定上限；不设上限的话，恶意查询可以把栈耗尽，让整个进程崩溃。
