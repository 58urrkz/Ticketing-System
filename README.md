# 票序 · SeatNote

票序是一个 Go 票务演示：看场次、选座、模拟付款、取电子票，再由主办方核销。新界面使用原生 HTML、CSS 和 JavaScript，没有前端框架、远程字体、图库或原版页面。

## 本地启动（Windows PowerShell）

安装并启动 Docker Desktop 后，在项目目录运行：

```powershell
docker compose up -d --build --wait
```

打开 <http://127.0.0.1:8082>。任选一个虚构场次，注册或以访客身份进入，选座后点击「模拟支付」。在「我的订单」中查看或保存电子票。要体验拒付后放座，可选「模拟付款失败」。默认不连接支付渠道，不产生真实扣款。

**核销演示。** 首次启动前，可在当前 PowerShell 设置专用演示账号，然后启动或重建应用。以下是仅用于本机演示的示例凭据，不得用于对公网部署；实际可改成任意专用值。

```powershell
$env:ADMIN_EMAIL = 'organizer@example.test'
$env:ADMIN_PASSWORD = 'Local-demo-Password123'
docker compose up -d --build --wait
```

在另一独立浏览器会话登录主办方，打开「工作台」，上传买家保存的二维码或输入票码，再试一次可看到已核销状态。可在主办方工作台发布新演示场次。默认只向当前电脑暴露应用端口；MySQL 和 Redis 不映射到宿主机。票序使用新的 Compose 项目和数据卷，不会自动读取旧 SeatLock 的数据。用 `docker compose down` 停止本地栈，不加 `-v` 就不会删除数据卷。

## 后端与测试

- Go/Gin 提供 API 和静态页面，MySQL 保存订单、票据和支付状态，Redis 承载等候与座位更新；保留既有的锁座、模拟支付与核销实现。
- 浏览器测试覆盖桌面及 390px 宽视口。使用本地运行的完整栈：先配置相同的主办方测试环境变量，然后运行 `npm ci`、`npx playwright install chromium`、`npm test`。默认 URL 为上方地址；可用 `SEATNOTE_TEST_URL` 指向独立测试栈。应使用专用演示数据库，测试会创建订单并核销。
- `npm run test:fixture` 使用本机模拟 API，只验证界面流程，不验证真实数据库或二维码解码。
- `go test ./...` 运行 Go 单元测试。若需运行 MySQL 集成测试，用 `SEATLOCK_TEST_MYSQL_DSN` 指定**独立**的 MySQL 8.4 测试库，并设置 `REDIS_ADDR`；保留原测试变量名以兼容现有脚本。Kafka 测试需单独提供测试 broker。Stripe 集成代码仅支持测试模式；本版本不宣称托管收银台完成真机验收。

## 来源和依赖

本版保留此前 Go 迁移中的后端工作，以独立实现的界面、虚构活动、文档、部署和浏览器测试替换原版材料。历史项目曾以 [HemashreeVI 的 Java SeatLock](https://github.com/HemashreeVI/SeatLock) 为参照；这个链接仅说明项目沿革，不是新版的演示地址。

源码包不附旧仓库提交历史、Java 工程、原版 UI 或截图，也不包含运行时数据库、node_modules 或容器镜像。第三方依赖仍受各自许可约束，见 [依赖说明](docs/dependencies.md)。本版未替项目所有者擅自选择开源许可证。
