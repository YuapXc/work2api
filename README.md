# work2api

用一个网关接入 WorkBuddy / CodeBuddy、Qoder、OpenCode、Croli 和国内 Trae。支持 OpenAI Chat、OpenAI Responses 和 Anthropic Messages，内置管理台和用户门户。

## 开始使用

**已有网关地址？** 在站点的 `/portal/` 登录，创建 API Key，从「可用模型」复制模型 ID，然后按[客户端接入指南](docs/api.md)配置。

**自己运行网关？**

1. 从 [Releases](https://github.com/YuapXc/work2api/releases) 下载适合你系统的程序包，校验后解压运行。
2. 打开[本地管理台](http://127.0.0.1:8787/admin-ui/)，按提示初始化管理员。端口如有变化，以启动窗口显示的地址为准。
3. 在「账号」中[接入一个渠道](docs/providers.md)，再到「API 密钥」为客户端创建密钥。
4. 打开「模型」，复制完整模型 ID。客户端使用下表中的地址和刚创建的 Key。

| 客户端类型 | 本地 Base URL |
|---|---|
| OpenAI Chat / Responses | `http://127.0.0.1:8787/v1` |
| Anthropic Messages | `http://127.0.0.1:8787` |

管理令牌 `ADMIN_TOKEN` 仅供管理和恢复使用。模型调用可能消耗渠道额度，请先确认账号与计费方式。

## 使用指南

如果你打开的是下载包中的 README，可查看[在线文档](https://github.com/YuapXc/work2api/tree/main/docs)。

- [客户端接入与调用示例](docs/api.md) · [渠道账号](docs/providers.md) · [统一模型路由](docs/model-routing.md)
- [Docker 与公网部署](docs/deployment.md) · [配置](docs/configuration.md) · [源码运行](docs/development.md)
- [门户与权限](docs/portal.md) · [更新、备份与常见问题](docs/operations.md)

## 免责声明

**本项目仅供学习、研究与技术交流，禁止用于商业用途、生产环境、批量调用或代理服务转售。** 请仅使用本人合法持有或已获授权的账号和数据，遵守各渠道服务条款及适用法律法规。

使用者自行承担部署和使用风险。渠道政策或接口可能随时变化，请留意账号额度、妥善保管密钥并定期备份。在适用法律允许的范围内，项目作者、维护者及贡献者不对使用本项目造成的账号停用、费用损失、数据丢失或泄露、服务中断等损失承担责任。

使用前请阅读[完整使用声明、免责声明与第三方许可](docs/usage-policy.md)。
