# 从源码运行

[返回首页](../README.md) · [下载已编译版本](deployment.md)

在项目根目录使用 Go 1.26.12 或更新的安全补丁版本构建。使用 Go 1.27 时请至少安装 1.27.4。程序已内嵌前端，直接构建无需 Node.js。

**Windows** 可双击 `scripts/run.cmd`，也可在 PowerShell 中执行以下命令。

```powershell
go build -o work2api.exe ./cmd/server
.\work2api.exe
```

**Linux / macOS**

```bash
go build -o work2api ./cmd/server
./work2api
```

启动后打开终端显示的管理台地址。

## 重新构建前端

只有修改过前端源码才需要此步骤。安装 Node.js 22.23.4 或更新的受支持版本，执行以下命令后重新构建 Go 程序。

```bash
npm --prefix webui ci
npm --prefix webui run build:embed
npm --prefix webui run check:embed
```
