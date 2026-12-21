# 配置说明

[返回首页](../README.md) · [部署说明](deployment.md) · [配置模板](../.env.example)

本地使用通常无需配置。首次配置时，在启动程序的工作目录执行以下命令之一。已有 `.env` 时请直接编辑，不要覆盖。

- Windows PowerShell：`Copy-Item .env.example .env`
- Linux / macOS：`cp .env.example .env`

去掉需要修改的配置行开头的 `#`，填写新值后重启程序。命令行参数优先，其次是系统环境变量，最后是 `.env`。如果修改后没有生效，先检查启动目录和同名环境变量。

签到、额度刷新、模型目录刷新和保活时间请直接在管理台「设置」中调整。修改旧版 `CHECKIN_HOURS`、`MODEL_REFRESH_HOUR` 或 `KEEPALIVE_HOUR` 不会更改当前任务时间。

## 常用配置

| 变量 | 默认值 | 说明 |
|---|---|---|
| `HOST` | `127.0.0.1` | 直接运行时仅本机可访问。设为 `0.0.0.0` 会监听所有网卡，请限制访问来源 |
| `PORT` | `8787` | 未指定且端口被占用时，依次尝试 8788 至 8790。显式指定后不自动换端口 |
| `ADMIN_TOKEN` | 空 | 对外部署请设置随机长令牌并启用 HTTPS，不能用作模型调用密钥 |
| `DATA_DIR` | `data` | 数据目录，迁移时请完整保留 |
| `DB_PATH` | `<DATA_DIR>/work2api.db` | 数据库路径 |
| `LOG_LEVEL` | `INFO` | 可选 `DEBUG`、`INFO`、`WARN`、`ERROR` |
| `LOG_TO_FILE` | `1` | 设为 `0` 只向终端输出运行日志，管理台调用记录仍会保留 |

设置管理令牌不会改变监听地址。默认情况下，设置非空 `ADMIN_TOKEN` 后允许外部 Host，并为公网域名启用安全 Cookie。除非需要覆盖自动策略，请保持 `ALLOW_EXTERNAL_HOST` 和 `ADMIN_COOKIE_SECURE` 两行注释。容器本地登录见 [Docker 部署](deployment.md#docker)。

## 请求与响应

| 变量 | 默认值 | 何时需要调整 |
|---|---|---|
| `MAX_REQUEST_BYTES` | 256 MiB | 上传图片或长对话收到 413 时，先检查代理和网关两处限制 |
| `REQUEST_BODY_READ_TIMEOUT_SECONDS` | 120 秒 | 上传慢导致超时时可调大。它不限制模型生成时间 |
| `MAX_RESPONSE_BYTES` | 128 MiB | 非流式回复或合成音频过大时可调大。流式回复不按累计大小截断 |
| `REQUEST_BODY_BUDGET` | `0` | 设为正数可限制同时缓冲的请求体总量。设为 0 仍保留单次请求上限 |
| `MAX_JSON_ITEMS` / `MAX_JSON_DEPTH` | 100 万 / 512 层 | 控制 JSON 结构数量和嵌套深度。分别设为 0 可关闭对应保护 |

名称以 `_BYTES` 结尾的选项及 `REQUEST_BODY_BUDGET` 都填写字节数，例如 256 MiB 填 `268435456`。调整这些值不会扩大模型的上下文窗口。模板中的管理、查询和读取并发设置也不会限制模型生成并发。

## 日志保留

调用记录默认保留 90 天，最多 10 万条。日志可能包含输入、输出及思考内容，请限制管理台和备份的访问权限。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `USAGE_RETENTION_DAYS` | `90` | 记录保留天数 |
| `USAGE_MAX_ROWS` | `100000` | 最大记录数 |
| `USAGE_CONTENT_MAX_BYTES` | `32768` | 每段正文最多保留的字节数 |
| `USAGE_CONTENT_RETENTION_DAYS` | `7` | 正文保留天数 |
| `USAGE_CONTENT_BUDGET_BYTES` | `536870912` | 正文总预算，默认 512 MiB |

表中各项设为 0 会取消相应限制，**不会关闭日志记录**。默认每 30 分钟检查一次（`USAGE_CHECK_INTERVAL_MIN`）。正文过期或超出预算后会优先清理旧内容，相关记录仍可查看用量和状态，已清理的正文无法再搜索。已有备份中的副本不受影响。

## Responses 历史续接

历史缓存在内存中，默认上限 256 MiB。启动前设置 `GOMEMLIMIT` 后，默认取其四分之一（最低 1 MiB，最高 256 MiB）。容器内存限制本身不会触发缩放。可用 `RESPONSE_HISTORY_BYTES` 指定字节数覆盖默认值。预算越小，历史越容易提前被淘汰。缓存有效期 6 小时（`RESPONSE_HISTORY_TTL_SECONDS=21600`）。任一项设为 0 可关闭网关续接缓存。重启后客户端需要重新发送完整历史。

缓存按需使用内存，预算只用于续接历史。服务器内存较小时可以降低预算，但旧对话可能更早失效。关闭缓存不会清除调用日志。

## Croli 可信节点

默认接受 Croli 免费池返回的 `croli.net` 子域名，要求 HTTPS、443 端口和 `/v1` 路径。其他节点需管理员核实后，在 `CROLI_TRUSTED_BASE_URLS` 中填写完整 HTTPS 基址，多个地址用英文逗号分隔。

节点会收到池密钥和请求正文。只添加可信地址，不要填写用户名、查询参数或片段。该设置不启用自动跟随跳转。
