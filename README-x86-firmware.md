# DMRHub x86_64 OpenWrt 固件（汉化版）

本仓库用于构建预装 **DMRHub 汉化版**的 x86_64 OpenWrt 固件，并支持应用/固件 OTA 更新。构建只能手动启动，推标签不会触发。

## 产物

GitHub Actions（`.github/workflows/build-firmware.yml`）每次运行产出：

| 文件 | 说明 |
|---|---|
| `openwrt-24.10.8-x86-64-dmrhub-*-squashfs-combined.img.gz` | 整机固件，预装 DMRHub，sysupgrade 直接刷 |
| `dmrhub_1.3.31-zh1_x86_64.ipk` | DMRHub 应用包，可单独 opkg 更新 |
| `version.json` | OTA 清单 |
| `checksums.sha256` | 校验和 |

全部发布到本仓库的 GitHub Release；`version.json` 同时发布到 Gitee（`xyinmaster/DMRHub-ota`），因为设备所在网络访问不了 github.com。

## 构建链

1. **前端**：Node 26.13.0，`npm ci && npm run i18n:check && npm run build`，把 2281 条中英词条编译进 `dist/`
2. **WASM 插件**：TinyGo 0.43.0，`go generate ./internal/plugins/builtin/...` 生成 `builtin.wasm.zst`
3. **后端**：Go 1.27.3，`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build`，静态二进制
4. **ipk**：手工打包 `debian-binary + control.tar.gz + data.tar.gz` 为 ar 归档
5. **固件**：OpenWrt 24.10.8 x86/64 ImageBuilder，`make image` 集成 ipk + LuCI 中文

## 汉化如何跟随上游

- 汉化以词条形式集中在顶层 `i18n/locales/zh-CN.json`（key 为英文原文）；前端构建时由 `i18n/scripts/sync-locales.mjs` 自动同步到 `src/i18n/locales/`
- 汉化相关工具脚本（codemod、词条检查、预览页）统一放在顶层 `i18n/scripts/` 和 `i18n/preview.html`
- 上游更新后，重新构建时 `i18n:check` 校验 2281 条词条对齐；新增词条会以英文占位并提示补翻
- 补翻只需编辑 `zh-CN.json`，无需改组件代码

## 分区方案（方案 B）

整机固件把磁盘分成三个分区，数据库与配置只放在 p3，不走 overlay：

| 分区 | 大小 | 文件系统 | 挂载点 | 用途 |
|---|---|---|---|---|
| p1 | 64 MB | ext4 | `/boot` | 内核与配置归档暂存 |
| p2 | 320 MB | squashfs + overlay | `/` | 系统，overlay 约 280 MB |
| p3 | 剩余空间 | ext4 | `/opt/dmrhub` | DMRHub 数据库、配置、本机备份 |

- `init.d/dmrhub-data`（START=15）：首次开机建 p3（`parted mkpart` + `mke2fs`），每次开机 `resizepart` + `resize2fs` 幂等放大，然后挂载；STOP=99 卸载
- `init.d/dmrhub`（START=95）：启动前校验 `/opt/dmrhub` 确实是 `/dev/*` 的 ext4 挂载，否则拒绝启动（不允许写 overlay）
- OTA 必须保留 p3：`sysupgrade` **不带 `-p`**（默认比对分区表，p1/p2 原地写，p3 保留）；带 `-p` 等于 `SAVE_PARTITIONS=0`，整盘 dd 覆写会把 p3 擦掉
- 分区尺寸部署后不可改：改了分区表比对结果不同，会整盘写；需先备份再整盘刷

## 使用

```sh
# 刷整机固件（保留配置）
sysupgrade -k <firmware.img.gz>

# 首次启动后配置路径
/opt/dmrhub/config.yaml

# Web 管理端口
3005

# OTA 检查更新
dmrhub-ota check
```

## 手动触发

构建没有自动触发：推标签、推 main 都不会启动，只有手动运行才会产出固件和新的 OTA 清单。

在 GitHub 仓库 Actions 页面选择 `Build DMRHub x86_64 OpenWrt Firmware`，点击 **Run workflow**，可指定上游 ref。命令行等价：

```sh
gh workflow run build-firmware.yml --repo 1083808255/DMRHub-openwrt
gh run watch --repo 1083808255/DMRHub-openwrt
```
