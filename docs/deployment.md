# 下载与部署

[返回首页](../README.md) · [配置说明](configuration.md) · [备份与排错](operations.md)

## 本机运行

从 [Releases](https://github.com/YuapXc/work2api/releases) 下载对应系统和架构的压缩包，核对 SHA-256 后解压运行。打开 [管理台](http://127.0.0.1:8787/admin-ui/) 初始化管理员。本地使用通常无需配置文件。

## Docker

在当前目录创建 `.env`，写入 `ADMIN_TOKEN=你生成的随机长令牌`，请替换示例值。仅在本机用 HTTP 登录时，另加一行 `ADMIN_COOKIE_SECURE=false`。公网 HTTPS 请保留自动设置。

将下面的 `vX.Y.Z` 换为实际发布的版本号。

```bash
docker run -d --name work2api --env-file .env \
  -p 127.0.0.1:8787:8787 -v work2api-data:/data \
  ghcr.io/yuapxc/work2api:vX.Y.Z
```

这个示例只在宿主机的 `127.0.0.1:8787` 开放端口。镜像内默认监听 `0.0.0.0`，数据目录为 `/data`，请保持模板里的 `HOST` 和 `DATA_DIR` 注释。

修改 `--env-file` 指定的文件后，需要重建容器才能应用新值。更新或重建时，请继续挂载同一个 `/data` 数据卷。

## HTTPS 与反向代理

1. 设置随机 `ADMIN_TOKEN`，通过 HTTPS 提供服务。限制公网访问 `/admin/` 和 `/admin-ui/`，不要公开数据目录、配置文件或备份。
2. 同机代理回源到 `http://127.0.0.1:8787`。跨容器时改用私有网络内的服务名和端口。
3. 保留用户访问的域名和端口。Nginx 可设置 `proxy_set_header Host $http_host;`。只接受来自可信代理的真实 IP 信息。
4. 为流式请求关闭代理缓存和响应缓冲，适当延长读取超时。

## Cloudflare Tunnel

同机部署时，Service URL 填 `http://127.0.0.1:8787`，HTTP Host Header 填公网域名。门户页面与 `/portal/api/` 要使用同一来源。若整个站点都通过隧道公开，记得单独保护管理入口。
