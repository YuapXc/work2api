# 渠道接入

[返回项目首页](../README.md)

在管理台「账号」页选择渠道并添加凭据。各渠道独立配置，调用模型以模型页或 `/v1/models` 返回的真实 ID 为准。

| 渠道 | 接入方式 | 模型前缀 |
|---|---|---|
| WorkBuddy / CodeBuddy，国内与国际 | 扫码授权、凭据文件导入 | `workbuddy/`，兼容裸 ID |
| Qoder，国内与国际 | 扫码授权、个人 PAT、Windows 本机凭据探测 | `qoder/` |
| OpenCode Zen / Go | 个人 API Key、可选匿名入口 | `opencode/` |
| 国内 Trae IDE / Work-SOLO | 网页授权、JSON 导入、本机登录态导入 | `trae/` |
| Croli（croli.net） | 网页授权（Clerk OAuth + PKCE） | `croli/` |

## WorkBuddy / CodeBuddy

支持多账号、成本与额度感知、会话粘性和故障切换，国内账号提供签到。桌面凭据无法解密时，改用网关扫码授权。

同一个 WorkBuddy UID 在不同企业中的凭据可以分别登记。旧账号保留原标识、授权和请求历史；新登记的企业账号按独立账号分配权限。新凭据缺少可核实的企业标识且与现有账号身份冲突时，请用目标身份重新授权。扫码页面会区分等待确认、临时限流和网络无应答。

当前授权范围内的账号全部处于账号或模型冷却时，`429` 会给出 `Retry-After`。它取最早可恢复的账号，最多提示等待 300 秒。Step-5 更名后，旧 `step-5-preview` 请求和统一组成员可以使用目录中的 `step-5`。

上游明确返回模型下线时，网关按实际站点记录，并从该站点的目录中隐藏模型。统一组可在输出前继续尝试其他获授权成员。原模型的显式调用仍按已有授权检查，成功后恢复该站点的目录项，下线记录一周后到期。上游给出的替代模型随错误提示返回，由客户端选择。

国内签到遇到明确的旧凭据失效时，可续期后重试一次。领取结果不明时先读上游活动状态，避免重复领取或重复计入奖励。

签到失败时会尽量显示经脱敏、截短的上游原因。声明工具的请求会过滤独占一行的 DSML 结束标签。只有标签残留、尚未输出且仍有尝试预算时，可重试一次，诊断调用不重试。

## Qoder

桌面请求使用 `1.1.107-hotfix.5`，IDE 仍沿用 `1.0.10`。统计以实际扣除的积分为准，明确为零时记零，只有折前价 `original_credits` 时保留未知。

管理员可设置优先激活账号，可重试故障时切换其他符合区域和模型要求的账号。用户贡献不改变管理员激活账号。

除了 `qoder/` 下的模型 ID，也可填写账号目录中的显示名，例如 `qoder/Qwen4-Max-Preview`。网关按实际模型检查权限；同一显示名对应多个获准模型时，请使用 `/v1/models` 返回的 ID。手动配置的模型映射优先。

`Step-5` 和 `Step-5-Preview` 对应 `jmodel`。旧 `hmodel` 请求只在该物理 ID 已不在当前可见目录，且目录确认 `jmodel` 的显示名为 `Step-5` 时映射到新模型。

Windows 可探测本机已登录凭据；无法解密时改用扫码授权。国内签到和额度刷新可在管理台开启，国际签到尚未支持；PAT 不支持设备令牌额度查询。

Qoder 返回可查询的排队状态时，网关可等待放行后继续调用；流式等待期间发送心跳。确认队列停滞或排队等待预算耗尽后，可在尚未输出且请求仍有效时尝试其他有权限账号。排队超时会说明原因，客户端取消立即停止，已输出的回答不会重放。 管理员可在请求日志详情查看累计等待、状态查询次数、队列人数及最后等待结果；仅记录状态摘要。

## OpenCode

在「编辑配置」中设置 Zen / Go Key 和匿名入口，保存后生效。也可使用 `OPENCODE_CONFIG` 指定配置路径。

官方匿名入口自动使用 `/inference`；自定义端点保持原地址，也可通过 `upstream.anonymous` 单独指定。可选的 `performance.attempt_timeout_seconds` 只限制连接至首次有效流事件的等待，默认不额外限制，流开始后沿用整次请求超时。

可在 OpenCode 配置中设 `performance.gzip_requests: true`，压缩发向官方推理端点的 JSON 请求。默认关闭。仅对可重读的 16 KiB 至 64 MiB 请求生效，体积至少减少 10% 才发送 gzip。自定义地址、已编码及带完整性检查的请求保留原格式。

配置官方 OpenCode Go Key 时，即使手动匿名开关关闭，目录也会列出 Zen 仍有效的免费文本模型。此类请求优先使用有权调用的 Go Key，复用 Console 返回的组织标识。Zen 明确返回 `401`、`402` 或 `403` 时，才在现有调用预算和账号范围内用 `public` 试一次；`429` 保留上游结果。Go 自有模型走 Go 入口。官方 Zen／Go 的 Chat 请求使用 `max_completion_tokens`。

管理员可在账号页的 OpenCode 配置中使用官方设备授权登录 Go 订阅，并选择订阅所在组织。授权、续期和凭据保存由后端完成；配置重载无需重新登录。启用订阅登录时暂停手动 Go Key 备用，断开后恢复；订阅调用失败不会自动切换到按量付费通道。

Go 订阅只发布官方授权返回的模型与接口，额度显示为未知，不推算剩余订阅量。凭据保存在 OpenCode 配置旁的 `.go-oauth.json` 文件中，在线备份会包含该文件。

官方目录的退役标记只用于官方入口。实际调用的退役或套餐拒绝只暂停对应入口的模型，并按 Zen 匿名入口、手动密钥层或 Go 订阅组织记录。切换上游地址后使用新地址的结果。其他已获授权的入口仍按原有路由规则处理。

不提供签到。匿名入口是系统资源，用户只能贡献个人 Key，Go 订阅授权由管理员管理。模型页价格为参考价，实际消费以对应通道账单为准。

## Croli

网页授权使用 Croli 公开的 Clerk OAuth 客户端与 PKCE 回环回调。令牌保存在 `<data-dir>/croli/accounts/`，文件名取账号 UID 的 SHA-256。启动时自动迁移旧版同名账号文件，遇到新旧文件冲突会停止加载该渠道，请先核对备份。远程部署时浏览器无法访问回环地址，可把整条回调地址粘贴回管理台完成同一套校验。

推理不能直接使用 Clerk 令牌。网关先用它换取免费池 Key（`csk_`），再为每个请求生成设备签名头；设备身份是本部署自己的 P-256 钥匙，保存在 `croli/device.json`，首次使用时登记到账号。Croli 每个账号最多绑定 3 台设备，名额用尽需要在 Croli 设置中移除旧设备。

首次生成设备时，网关以运行环境的主机名和公钥计算机器摘要。登记时会向 Croli 发送包含主机名的设备名、系统类型、架构、机器摘要、公钥和签名。已有设备沿用保存的名称和摘要。为兼容原作者的登记流程，协议字段 `keyStorage` 保留 `keychain`。私钥实际存放在上述本地 JSON 文件中，未使用系统钥匙串。请保护数据目录及备份。设备文件不可读或损坏时会保留原文件并停止加载该渠道，请优先恢复备份。

免费池未提供地址时使用 `https://ds.croli.net/v1`。池返回的其他地址默认只接受 `croli.net` 子域名的 HTTPS、标准 443 端口和 `/v1` 路径。网关跳过不可信候选，全部不符合时停止发送。管理员核实其他推理节点后，可设置环境变量 `CROLI_TRUSTED_BASE_URLS`，以逗号分隔完整 HTTPS 基址，包含路径，不能带用户名、查询参数或片段。配置在启动时读取，每个地址只匹配对应主机、端口和路径。追加前请确认该节点可接收池密钥与请求正文。

服务端请求不自动跟随 HTTP 跳转。追加可信基址只允许直接使用官方池下发的对应地址，不能让网关根据跳转再次发送密钥、授权表单或推理正文。若节点调整，请核实官方池已直接返回新的基址。浏览器网页登录及 OAuth 回调不受影响。

上游同时提供 Chat、Messages 与 Responses 端点，请求按客户端协议直连对应端点，不做二次转换。图像与视频模型不在目录中列出。余额与每日试用额度来自 Croli 积分接口，签到由上游任务中心判定，已领取、未开放或需要验证码都会如实返回。

## Trae

国内 IDE 与 Work/SOLO 分别授权、读取各自模型目录，同一上游用户共用账号归属和余额资源。国际版尚未接入。

个人目录批量读取聊天、SOLO 和 Builder 模型，批量无条目时再分别读取。两次均无原始条目时保留该授权身份上一次成功的目录。调用使用选中条目所属的函数；开启 Max 时，目录明确给出的 `__max` 模型使用其所属函数和输出上限。

个人目录仍使用 `step-5-preview` 时，可用 `trae/step-5` 调用，实际请求使用目录中的原模型 ID。

企业账号在授权时选择「企业账号」，从企业控制台登录。账号目录里已启用的企业内置聊天模型可直接调用；网关使用该模型的身份和输出上限。企业控制台按席位额度展示和调度；明确收到 4245 且尚未输出时，可切换到个人网关，并记住该账号的选择。个人网关使用个人 Credits，另一类额度仅作参考，两者不混算。

企业席位按租户产品使用人民币或 Tokens。Tokens 席位按控制台返回的万 Tokens 换算额度，使用本席位各模型的累计 Tokens。账期重置时间在额度构成里展示。

实时目录明确支持且窗口更大时，默认启用 Trae Max 大窗口；可在设置页的 Trae 选项中关闭，模型目录与实际请求同步切换。更大窗口允许更多输入，实际消费以上游计费为准。

企业自定义模型的目录若提供受支持的专用端点与配套 Key，优先按官方客户端方式直连；登录 JWT 不会发送到专用端点，专用 Key 不对模型目录或日志公开。输出前失败时可在本次尝试预算内回退企业网关，输出开始后不会重放。管理员可在请求日志中区分企业控制台、企业模型直连与个人网关路线。

远程部署时，浏览器无法直达回调地址可按授权窗口提示手工提交回调。自动签到和额度刷新可在管理台开启；签到经上游确认后显示已知奖励金额；未返回金额时不估算。未确认的模型价格不展示为免费。调用采用聊天与调用方工具模式，不启用上游远程 Agent。

Trae 确认签到成功后优先显示领取接口返回的奖励。领取接口省略金额时，使用领取前可领的 `credits`，另发的加成额度不计入签到。设备已参与或此前已领取时，不重复记录奖励。

用户贡献与撤回规则见 [用户门户](portal.md)，完整迁移使用 [在线备份](operations.md)。

## 模型信息

模型页展示上游确认的上下文、输出上限、图片与工具能力、思考档位和成本信息。WorkBuddy 优惠规则按区域及账号适用范围展示，优惠标签不承诺本次调用免费。

Trae 成本系数读取目录当前倍率，已含上游当前优惠；多账号或产品倍率不同时显示范围，优惠时段可在标签气泡中查看。倍率不是每百万 Tokens 单价，缓存过期或字段缺失时不推断价格。

成本系数仅在对应渠道内比较，未知价格显示 `—`，不能视为免费。资源包余额与到期时间在账号页查看，临期额度会提示。


## 流式与目录兼容

WorkBuddy 的「合并思考碎片」默认开启，可在设置页关闭。首段思考立即发送；后续按 300 毫秒、8 KiB 或块结束刷新。正文、工具、用量及结束事件保持顺序，大帧和多候选帧原样转发。原生 Messages 与非流式调用沿原链路处理。符合长期 Token 条件的可续期登录会提前续期；失败时退避，仍有效的访问 Token 不因一次提前续期失败而被丢弃，已确认授权失效的处理规则不变。

Qoder 在确认排队时登记对应请求租约，结束、取消或放弃后按官方协议尽力释放；释放最长 3 秒且不阻塞响应。恢复要求同时满足不再排队和服务未明确不可用。桌面设备身份使用配套的客户端版本与聊天声明，旧 IDE 身份保留原协议；这些兼容不能代替失效账号重新授权。

Trae 企业 Token 的 SaaS 标记可位于顶层或 `data.scope`，顶层明确值优先。只有与预设重名的企业模型使用 `provider//config_name` 区分，发往上游的仍是原配置名及企业来源；未重名模型不批量改名。明确 4026 窗口拒绝时，可在原尝试预算内换其他有权账号，保留完整历史；不冷却整个账号，也不把其他账号的实测窗口统一当成固定上限。

Trae 国内个人账号的目录按上游套餐限制展示模型，Max 窗口随模型一起过滤。套餐或模型限制未知时沿用上游目录。明确的套餐拒绝只影响对应账号身份和模型，最多 6 小时，确认套餐变更后提前解除。参考 [Trae 插件](https://github.com/magpie-community/plugins/commit/f43ec7301aba6a075a8222170f3643f004717e91)。

国内个人账号刷新目录时同时读取 SOLO 和 IDE。SOLO 已列出的模型优先使用 SOLO 目录与身份，只有 IDE 独有模型用对应的 IDE 版本和目录函数出站。IDE 查询失败时仍使用 SOLO 结果。参考 [Trae 双目录实现](https://github.com/magpie-community/plugins/commit/8a6241b758d0)。

Trae 业务码 `4011` 按 HTTP 429 处理。国内账号连续限流达到 30 分钟，或闲置至少 30 分钟后首次请求即被限流时，网关会提示持续限流。正常收到首个事件时清除连续记录。管理员可开启「持续 4011 延长冷却」，让这类请求的重试间隔与账号冷却至少为 30 分钟，默认关闭。

额度和签到明确拒绝当前授权时，可在同一操作内尝试一次续期，成功后继续。领取已经发出且结果未知时，后续只查询签到状态，避免重复领取。

WorkBuddy 在尚未输出时遇到无正文的 HTTP 550，或已准备的正文至少 2 MiB 且连接被重置，会在现有恢复次数内，用同站点的只读额度接口确认授权。只有额度接口明确拒绝授权才进入续期。已明确撤销的刷新令牌需由新凭据替换。

Trae 的「回填已结算用量」默认关闭，仅用于国内个人网关，不用于企业席位金额或专用端点直连。开启后，流式查询预算为 400 毫秒，非流式为 2.5 秒，单次查询最多 2 秒；拒绝不重试，未更新账单有限等待。按账号、产品和会话保存有界累计基线，只在能归属当前调用时回填积分和缓存；并发重叠、回退、未结算及缺失字段保留未知，不把它们记为零消耗。正的上游缓存读数优先。查询失败不影响已生成回答，关闭时不发账单请求。


## 调用兼容与语音来源

WorkBuddy Chat 按官方客户端规则合并 `extra_fields`。客户端下一轮遗漏该字段或传入 `null` 时，网关按工具调用 ID、助手正文或思考内容找回对应轮次。客户端自带的对象、数组和已有思考文字保持原值。记录按调用方、会话、账号、产品及模型隔离，最多 2048 轮、64 MiB；淘汰或重启后不再恢复。上游明确拒绝签名时，只在尚未输出且仍有尝试次数时，移除本地补入的签名再发一次。

WorkBuddy 语音接口、WAV 封装、PCM 采样转换及 Chat 签名合并参考 [magpie-community/plugins](https://github.com/magpie-community/plugins)，对应提交 [6495fb6095a0](https://github.com/magpie-community/plugins/commit/6495fb6095a0) 与 [d06585946264](https://github.com/magpie-community/plugins/commit/d06585946264)。接口参数见 [API 文档](api.md)。这些实现使用 Go 标准库，并复用网关现有的媒体授权、账号凭据和任务记录。

WorkBuddy 提前续期拿到相同的访问令牌时会延后再次尝试。凭据没有实质变化时沿用原文件。结构化拒绝保留业务码和请求编号，从扩展详情中读取原因、参数及模型侧错误码。Chat 的非流式回复达到输出上限时保留 `length`，并去掉参数尚未写完的工具调用。

Qoder 目录按 [buddy-proxy 的视图合并规则](https://github.com/jsongo/buddy-proxy/commit/d174f2b) 补充上游系统模型，保留当前设备身份。部分视图失败且没有可展示的模型时，保留上次目录；所有视图均成功时接受空目录。调用明确返回 `billable:false` 时，日志记录实扣为零；其余依次读取 `credit`、`credits`、`original_credits`，缺失时保留未知。精确的 Kimi Code CLI 身份开场兼容参考 [buddy-proxy](https://github.com/jsongo/buddy-proxy/commit/30fa431)，只应用于首条系统消息，保留用户内容和工具结果。

Qoder 的会话拒绝使用 `content_filter` 和业务码 `406`。尚未发出流式事件时返回 HTTP 400，排队心跳或其他事件已发出时则在流内返回同类错误。自动签到按账号等待活动开放或结束当期检查，已确认不符合资格的免费账号当天不再重查。管理员仍可手动签到。

Qoder 明确提示当日套餐额度用尽时，按 429 返回并保留上游原因。设置页的「额度用尽后继续使用 Credits」默认关闭。开启后，仅当上游明确返回 145 或 146、且模型尚未输出时，网关才在原有发送预算内确认一次。确认后可能扣除账号 Credits，诊断测活不参与。

Trae 会保留上游明确给出的刷新令牌到期时间，并在到期前最多一天、且不超过令牌寿命一半时提前续期。只有刷新令牌临近到期、当前访问令牌仍有效时，提前续期失败可沿用现有访问令牌。确认已拒绝的刷新令牌在本进程内不再发送。

WorkBuddy 桌面请求使用国内 5.12.3、国际 5.12.4 对应的协议版本。普通模型调用发送 `X-Private-Data: true`。自定义模型调用省略 `X-Private-Data` 和 `X-Agent-Intent`，续期后的请求沿用同样规则。

WorkBuddy、Qoder 和 Trae 在续期被明确拒绝后，会短暂重读本地凭据，允许接手其他进程刚写入的同一身份的新令牌。服务进程中已生效的续期如果暂时无法保存，会在下次使用时尝试补写。

### magpie-community/plugins 许可

```text
MIT License

Copyright (c) 2026 magpie-community contributors

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```
