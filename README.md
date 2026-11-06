# jsonpath

一个 Go 语言的 JSONPath 实现，遵循 [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535)。JSON 的解码和编码都使用 Go 1.27 标准库中的 `encoding/json/jsontext`。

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

nodes, err := p.QueryJSON(data)           // 也可以先 jsonpath.ParseJSON(data)，再调用 p.Query(v)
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

`*jsonpath.Value` 实现了 `encoding/json` 和 `encoding/json/v2` 的序列化接口（`MarshalJSONTo` 和 `UnmarshalJSONFrom`）。对象成员会保持原始顺序，数字会保留原始文本。`Value` 是不可变的：`Array`、`Object` 会复制传入的切片，反序列化只能写入零值 `Value`（否则返回 `ErrNotZeroValue`）。任意 Go 值可以用 `jsonpath.ValueOf(x)` 转成 `*Value`；只需要值、不需要路径时可用 `p.QueryValues(v)`，开销更小。只需要一个结果时，`p.QueryOne(v)` 要求结果恰好一个（否则返回 `ErrNoMatch` 或 `ErrMultipleMatches`），`p.QueryFirst(v)` 返回第一个结果。

## 流式查询

`Stream` 和 `StreamDecoder` 直接在 `jsontext` 的 token 流上执行查询，边读边输出结果。结果的值、顺序、路径与 `Query` 完全一致。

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
| `.name` `['name']`、`*`、非负索引 `[3]`、正步长且边界非负的切片 `[1:10:2]` | 流式执行，不匹配的部分直接跳过，不会构建成 `*Value` |
| 过滤器 `[?...]`（只引用 `@`） | 流式遍历候选元素，每次只解析当前这一个元素来判断 |
| `..`、负索引、负步长切片、多选择器 `[0,1]` | 只把当前子树解析到内存中，再执行剩余的段 |
| 过滤器中引用了 `$` | 整个文档解析到内存中执行 |

`p.StreamPrefix()` 返回两个数：流式执行的前缀段数和总段数。

## 测试

```powershell
go test ./...
```

`testdata/cts.json` 来自官方 [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)，当前全部用例都能通过。

## 与规范不同的地方

- I-Regexp 中字符类外的 `^` 和 `$` 会按锚点处理，这与 CTS 和主流实现一致。
- 字符类内的 `\p{Cn}` 不受支持；字符类内的 `\p{C}` 不匹配未分配码位。原因是 Go 的 `unicode` 包没有 Cn 表。
