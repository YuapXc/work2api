# 客户端接入

[返回首页](../README.md) · [添加渠道账号](providers.md)

## 填写地址和密钥

从管理台「API 密钥」或用户门户创建 API Key。远程使用时，将示例中的 `http://127.0.0.1:8787` 换成你的 HTTPS 站点地址。

| 协议 | 常用 Base URL | 最终请求路径 |
|---|---|---|
| OpenAI Chat | `http://127.0.0.1:8787/v1` | `POST /v1/chat/completions` |
| OpenAI Responses | `http://127.0.0.1:8787/v1` | `POST /v1/responses` |
| Anthropic Messages | `http://127.0.0.1:8787` | `POST /v1/messages` |

如果客户端自动添加 `/v1`，地址末尾就不必再填。请求头使用 `Authorization: Bearer <API Key>`，Messages 也支持 `x-api-key`。

## 获取模型并试用

在同一个 Bash 窗口依次运行下面两条命令。按提示输入 API Key，输入时不会显示字符。

```bash
read -rsp 'API Key: ' API_KEY && echo
curl http://127.0.0.1:8787/v1/models \
  -H "Authorization: Bearer $API_KEY"
```

从返回的 `data` 中选择聊天模型，用它的 `id` 替换下方的 `完整模型 ID`，保留渠道前缀。`model` 最长 512 个 UTF-8 字节，包含前后空白。查询列表不会生成回答，下面的测试请求可能产生费用。

```bash
curl http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"完整模型 ID","messages":[{"role":"user","content":"你好"}],"stream":true}'
```

客户端无法自动获取模型时，可手动填入完整 ID。Claude Code 等使用多个模型的客户端还需配置辅助模型。切换渠道时只需换模型 ID，也可以使用[统一模型名](model-routing.md)。

模型列表只显示当前 Key 有权访问的模型。列表为空时，先检查[模型权限](portal.md#模型权限)和渠道账号状态。建议每次都填写 `model`，避免误用默认模型或选错渠道。

## 会话与工具

- 三种聊天协议均支持流式和非流式请求。图片输入、思考档位和工具能力以模型页为准。工具由客户端执行。
- Responses 用同一 Key 发送 `previous_response_id` 和本轮 `input` 即可续接。需要沿用的 `instructions` 和 `tools` 请再次传入。历史仍可能计入用量。
- 续接历史默认保留 6 小时。重启、过期或缓存淘汰后，遇到 `previous_response_not_found` 请重发完整历史。`store: false` 不保存本轮续接记录，调用日志另受[日志保留设置](configuration.md#日志保留)控制。
- `length` 表示回答未完成，可调整输出上限或缩短输入。`reply_loop` 表示工具参数持续输出空白，请检查工具定义后再试。

`POST /v1/messages/count_tokens` 提供估算值。OpenCode 的 SystemOne 决策模型使用 `POST /v1/systemone`，提交 `state` 和 `questions`。

## 媒体与语音

可直接使用管理台或门户的媒体工作台。通过 API 调用时，请从模型页选择具备对应能力的 WorkBuddy 模型，显式传入 `model`。

| 功能 | 请求 | 必要信息 |
|---|---|---|
| 图片生成 | `POST /v1/images/generations` | `prompt`，可选 `size` 和 `n` |
| 图片编辑 | `POST /v1/images/edits` | `prompt` 和 `image`，支持图片 data URL 数组或文件上传 |
| 视频生成 | `POST /v1/videos` | `prompt`，图生视频另传 `image_url` |
| 视频进度 | `GET /v1/videos/{id}` | 使用提交时的 Key 和返回的任务 ID |
| 视频素材上传 | `POST /v1/media/uploads` | 视频模型和 `file` 对象，含 Base64 字段 `data` 与类型 `mime` |
| 任务记录 | `GET /v1/media/tasks` | 查询单个任务用 `GET /v1/media/tasks/{id}` |
| 语音合成 | `POST /v1/audio/speech` | `workbuddy/workbuddy-tts` 和 `input`，默认 WAV，可选 `response_format: pcm` |
| 音频转写 | `POST /v1/audio/transcriptions` | `workbuddy/workbuddy-transcribe`，通过 multipart 的 `file` 上传音频 |

视频提交成功后返回 `202` 和任务 ID。请用同一 Key 查询进度，直至状态变为 `completed` 或 `failed`。上传参考素材只会获得临时链接，仍需单独提交生成请求。

语音合成仅支持 WAV（16 kHz）和原始 PCM（24 kHz），使用固定声音。需要纯文本转写时设置 `response_format=text`。国际版 `workbuddy-transcribe` 仅接受 WAV（PCM 或 32 位浮点，采样率至少 4 kHz），单段最长 2 小时，仍受网关上传大小限制。国内 `workbuddy/wb-asr` 还支持上传视频或传入 `audio_url`；设置 `async=true` 后通过任务 ID 查询结果。

媒体请求超时后，先检查任务记录或响应头 `X-Media-Task-Id`，避免重复扣费。产物链接可能过期，请及时下载。
