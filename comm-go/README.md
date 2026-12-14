# comm-go

openbkn Go 公共依赖库。回迁自独立仓 `openbkn-ai/bkn-comm-go`，module path 现为
`github.com/openbkn-ai/bkn-foundry/comm-go`。

开发、构建和测试需要 Go 1.27.4 或更新版本。CI 从本模块的 `go.mod` 读取 Go
版本；消费者升级到本模块的新版本时，也需要使用 Go 1.27.4 或更新版本。

## JSON 编解码与 Garble 构建

`httperrors`、`rest`、`hydra`、`audit` 和 `crypto` 在普通和 Garble 构建中统一使用
`github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec`。该包基于 Go 标准库
`encoding/json/v2`，将解码进空 `any` 的数字保留为 `encoding/json.Number`。
`rest.HTTPClient` 返回的动态 JSON 数字也使用该类型。解码默认拒绝重复的对象键和无效的
UTF-8，结构体字段名区分大小写。`UnmarshalDecode` 每次从 `jsontext.Decoder` 读取一个值。

编码时，nil slice 和 map 分别输出 `[]` 和 `{}`。`omitempty` 根据编码后的 JSON 值判断，
因此 `false` 和 `0` 会保留。需要省略 Go 零值的字段可用 `omitzero`。
`rest.ReplyError` 遇到旧版可编码的错误详情时会兼容重试，保留原 HTTP 状态码和业务错误码。

例如，在已引用包含该变更的 comm-go 版本的 bkn-safe EE 模块中：

```bash
CGO_ENABLED=0 garble build -trimpath -tags 'noasm' \
  -ldflags '-s -w' -o bkn-safe-ee ./cmd/bkn-safe-ee
```

模块清单仍记录 Gin 的 Sonic 间接依赖，显式设置 `sonic` 构建标签时 Gin 会启用它。
其他依赖也可能引入 Sonic，可用服务实际使用的构建标签运行 `go list -deps` 检查。

## 本地联调

本地联调通过仓库根目录的 `go.work` 使用工作区中的 `comm-go`，不在消费者的
`go.mod` 中添加本地 `replace`。例如，在仓库根目录执行：

```bash
go work init ./comm-go ./adp/bkn/bkn-backend/server
# 已有 go.work 时，用 go work use 添加需要联调的模块
go work use ./vega/vega-backend/server
```

`go.work` 和 `go.work.sum` 按仓库约定不提交。消费者的 `require` 仍需固定到已发布的
`comm-go` 版本；使用 `GOWORK=off` 验证独立构建，确保 CI 和镜像构建不依赖本地源码。

## 改完之后：谁负责让消费者用上

comm-go 与各服务是**各自独立的 Go module**，同一个仓也不例外。消费者的 `go.mod`
里钉着一个版本，那行不会自己变。所以改公共库永远是两步——先合库，再让消费者
指过去——而且单体仓也没法把两步塞进同一个 PR：`require` 的那个版本得先存在。

第二步由谁做，取决于改动的性质：

| 改动 | 谁负责 | 为什么 |
| --- | --- | --- |
| **加 API**（新函数、新类型、新包） | 用它的人 | 你要用就编不过，立刻发现 |
| **改行为**（bug 修复、安全修复、语义变更） | **改 comm-go 的人**，合并后立刻 bump 各消费者 | 编译照过、测试照绿、行为是旧的——不会有任何东西报错 |

第二类是这条规矩存在的全部理由。举个真实的：`entitlement` 修过一个「hub 不可达
时许可判定被冻住」的洞（掐掉出向流量就永久有效）。修完不 bump，那个绕过就一直
在线上，而没有人「需要」这次改动——没有缺失的符号会提醒任何人。

怎么 bump：

```bash
cd <消费者目录>
go get github.com/openbkn-ai/bkn-foundry/comm-go@<main 上的 commit>
go mod tidy && go build ./... && go test ./...
```

找出所有消费者：

```bash
# 要求路径后面跟着版本号，否则 comm-go/go.mod 的 module 行也会命中
grep -rlE 'openbkn-ai/bkn-foundry/comm-go v[0-9]' --include=go.mod . | xargs -n1 dirname
```

## 版本

日常钉 commit（`go get ...@<sha>`，落成 pseudo-version），正式发布才打
`comm-go/vX.Y.Z` 并让消费者钉 tag。

日常不打 tag，是因为 tag 不可撤回：Go 的 proxy 一旦缓存就永久保留，源仓删掉 ref
也照样发。给每次合并都发一个版本号，等于把版本序变成提交日志。pseudo-version
指向的 commit 在 main 上同样永久可达，坐标一样诚实，只是读不出语义。

## 包

- `entitlement` —— EE 版本门控：按档位判定（`AtLeast`）、装配注册表、
  从 bkn-safe 取证书并本地验签的 hub 客户端。设计见 bkn-docs
  `docs/shared/licensing/ee-design.md`。
- `entitlement/socket` —— 插座通用注册表，各服务的插座（`mcptool`、将来的
  `httproute`）共用它来保证「注册只在装配期、必须声明能力与档位、重复键必炸、
  列举稳定排序」这四条。
- `knversion` —— bkn-backend 因请求里的知识网络版本而拒绝时使用的 7 个错误码及其文案。
  经 bkn-backend 读取的服务（如 Context Loader）和 bkn-backend 的查询路由原样返回这些错误码；错误码在一个进程里
  只能登记一次，所以由这里统一登记，各服务引用，不再各自声明。
- `notify` —— 向 bkn-notify 发布站内通知、关闭提醒的客户端。`BKN_NOTIFY_URL` 为空时什么都不做；
  字段在本地校验后入队立即返回，后台发送，失败重试后丢弃并在日志中计数。单元测试用 `Recorder`。
  通知类型与参数见 `docs/api/bkn-notify/kinds.md`。
- 其余（`audit` `common` `crypto` `db` `hydra` `i18n` `logger` `middleware`
  `mq` `otel` `rest`）为回迁前既有的基础设施封装。
- `rest` 的出向 HTTPS（`NewHTTPClient*`、`NewOpenSearchClient*`）按环境变量决定是否校验证书：
  `OUTBOUND_TLS_INSECURE_SKIP_VERIFY` 未设或为 `true` 时不校验（与过去一致，默认安装的
  端点多是自签证书）；设为 `false` 时按系统信任库校验，`OUTBOUND_TLS_CA_FILE` 可追加一份
  PEM CA。进程内首次建客户端时读取一次。

### 第三方源码

`db/driver/kingbase/gokb/` 是人大金仓（KingbaseES）官方 Go 驱动的源码，版权归
中电科金仓（北京）科技股份有限公司。它被 `db/driver/rds.go` 无条件 import，因此
链接进每个用到 `db/driver` 的服务。来源说明与第三方 license 例外待归档。

## AES-GCM 加密

`crypto.NewAESGCMCipher(key []byte) (crypto.Cipher, error)` 接受 16、24 或 32 字节的原始 AES 密钥，
分别对应 AES-128、AES-192 和 AES-256；密钥长度不合法时返回错误，不截断、折叠或派生密钥。
生产密钥由部署方通过安全随机源生成并管理；配置文件的 Base64 解码由调用方负责。

```go
c, err := crypto.NewAESGCMCipher(key)
if err != nil {
    return err
}
encoded, err := c.Encrypt(plaintext)
if err != nil {
    return err
}
restored, err := c.Decrypt(encoded)
```

每次 `Encrypt` 自动生成独立的 12 字节随机 nonce，返回
`Base64(nonce || ciphertext || authentication_tag)`，认证标签为 16 字节。
nonce 与密文一起保存，不需要额外字段。`Decrypt` 自动提取 nonce 并校验认证标签；
非法编码、截断、篡改或错误密钥均返回错误，不返回部分明文，也不回退其他格式。
空字符串、Unicode 和尾部零字节均原样往返。返回值不包含业务前缀，前缀由使用方处理。

同一实例可并发调用。使用同一密钥加密的消息数量应少于 `2^32`，达到之前须更换密钥；
已保存密文仍需要原密钥解密。`Cipher.Signature` 对该实现返回不支持错误，不终止进程。
新增接口不改变既有 `NewAESCipher` 的 ECB 行为或 `NewRSACipher`。

## HTTP 错误与 i18n

`i18n` 提供语言协商、context 语言传递和消息模板渲染；`httperrors` 提供错误码注册、HTTP 错误构造、渲染与序列化；`rest` 提供 HTTP 响应写出。
设计说明见[共享错误国际化与 metadata 方案](https://github.com/openbkn-ai/bkn-docs/blob/main/docs/shared/decisions/issue-2375-error-i18n-metadata.md)。

消息使用 Go map 定义，随代码编译。每个模块按 `<module>_zh_cn.go`、`<module>_en_us.go` 分别维护中文和英文消息，
消息 key 使用错误码，文案包含完整的错误描述及处理指引。例如：

```go
// errors_en_us.go
var errorsEnUS = i18n.I18nMessages{
    Locale: i18n.AmericanEnglish,
    Messages: map[string]string{
        "Example.InvalidField": "Field {{ .field }} must not exceed {{ .limit }} characters.",
    },
}

// errors_zh_cn.go
var errorsZhCN = i18n.I18nMessages{
    Locale: i18n.SimplifiedChinese,
    Messages: map[string]string{
        "Example.InvalidField": "字段 {{ .field }} 不能超过 {{ .limit }} 个字符。",
    },
}
```

启动时串行注册消息、设置默认语言、检查语言包，最后注册错误码：

```go
i18n.RegisterI18n(&errorsZhCN)
i18n.RegisterI18n(&errorsEnUS)
i18n.SetDefaultLocale(i18n.SimplifiedChinese)
if err := i18n.ValidateMessageBundles(); err != nil {
    panic(err)
}
httperrors.Register([]string{"Example.InvalidField"})
```

`RegisterI18n` 每次接收一个 `*I18nMessages`，去除消息 key 和文案的首尾空白后编译模板。
空 key、空文案、非法模板或重复 key 会导致 panic；同次注册在检查全部 key 冲突后才追加消息。
语言值直接使用 `i18n.SimplifiedChinese`、`i18n.AmericanEnglish` 等语言常量，不做规范化。
公共消息及公共错误码由包初始化自动注册，业务消息和错误码由启动层显式注册；已有消息不得覆盖。
注册仅用于启动阶段，不支持运行时注册或重载。

`ValidateMessageBundles()` 以 `DefaultLanguage` 为基准检查各语言的消息 key 集合，要求提供 zh-CN 和 en-US，发现第一个问题即返回 error。
不同语言允许使用不同的模板参数。`ValidateMessages(ids...)` 检查指定消息 ID 在全部已注册语言包中是否存在，不执行模板；
`httperrors.Register` 会调用该检查，重复错误码或缺失消息会导致 panic。

HTTP 语言协商、context 读写和请求头常量位于 `i18n/language.go`。
默认语言为中文，可在启动时通过 `SetDefaultLocale` 设置已注册的语言，或通过 `SetLang` 解析支持的语言别名。
请求可使用 `rest.LanguageMiddleware()` 解析 Accept-Language，也可通过 `i18n.WithLanguage` 显式传递语言。
`WithLanguage` 直接保存已解析的 `Language`，应传入语言常量或 `NormalizeLanguage` / `ResolveLanguage` 的结果，不再规范化别名。
`Language` 是独立字符串类型，并不保证值合法；例如 `"en-us"`、`"fr-FR"` 经 `WithLanguage` 存入后，
`GetLanguageByCtx` 会回退到 `DefaultLanguage`。

```go
err := httperrors.NewHTTPError(ctx, http.StatusBadRequest, "Example.InvalidField").
    WithMetadata(map[string]any{"field": "title", "limit": 10})
rest.ReplyError(c, err)
```

`NewHTTPError` 保存选定语言，不立即生成文案。`WithMetadata` 将参数复制到错误自身的 map 并原地合并，后写覆盖同名键（含 nil），
nil/空 map 不改变已有值。metadata 同时用于模板渲染和响应 JSON，只能传入允许公开的数据；嵌套值共享，传入后不得修改。
`WithErrorDetails` 设置允许公开的 JSON 数据，不参与模板渲染。

`Render() error` 直接更新错误的 `BaseError.Description`，失败时清空旧描述并返回渲染错误，不写日志。
装配和渲染会修改错误对象，不支持对同一对象并发操作。
`BaseError` 是响应 DTO，直接编码或调用其 `Error()` 只输出现有字段，不执行渲染。
需要读取文案的调用点应先显式调用 `Render()`。

`i18n.Render(language, messageID, metadata)` 按语言和消息 ID 精确查找模板，不回退到默认语言。
模板使用 `missingkey=default`：缺失参数输出 `<no value>`，条件按空值处理；参数类型错误、越界索引等执行失败会丢弃部分输出并返回错误。
`*i18n.RenderError.Kind` 区分 `LocaleMissing`、`MessageMissing` 和 `TemplateExecution`，诊断只包含语言、消息 ID 和错误类型。

`HTTPError.MarshalJSON` 在值副本上渲染并编码 `BaseError`，不写日志，仅返回 JSON 编码错误；需要检查渲染错误时应显式调用 `Render()`。
`HTTPError.Error()` 返回 JSON 字符串，编码失败时记录诊断并返回错误码。
`ReplyError` 显式渲染、记录渲染诊断并编码响应；渲染失败保留业务状态码、错误码、metadata 和 error_details，JSON 编码失败转公共 500。
非 HTTPError 转为公共 500，其原始错误文本写入 error_details，调用方应将需要控制公开内容的错误显式映射为 HTTPError。
Content-Language 使用最终响应错误选定的语言。

响应包含 error_code、description、error_details 及非空时的 metadata，不包含 solution/error_link。
消费者可在 description 为空时展示 error_code。

### 包依赖与迁移

`httperrors` 依赖 `i18n`，不直接依赖 `rest` 或 Gin；`rest.ReplyError` 接收并处理 `*httperrors.HTTPError`。
`i18n` 当前包含 Gin context 适配，因此 Gin 仍是传递依赖；本次仅拆分错误包。
业务层构造错误时可直接依赖 `httperrors`，只有 HTTP 适配层需要依赖 `rest`。

错误相关 API 已从 `rest` 移至 `httperrors`，旧包不保留转发或类型别名。
消费者升级时，将 `rest.BaseError`、`rest.HTTPError`、`rest.NewHTTPError`、`rest.Register` 和 `rest.PublicError_*`
替换为对应的 `httperrors.*`，并添加 `github.com/openbkn-ai/bkn-foundry/comm-go/httperrors` import。
`rest.ReplyError`、`rest.ReplyOK` 和语言中间件继续保留在 `rest`。
本次拆包不改变错误响应 JSON、错误码、渲染行为和 HTTP 状态码。
