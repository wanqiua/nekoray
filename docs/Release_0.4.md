# NekoRay_BY_WanQiu 0.4

0.4 修复 Windows TUN 模式下断网及 URL 测试不通的问题。历史 0.35 标签和发行文件保持原样。

## Windows TUN 修复

- 修复 `nekoray_core` Windows 出站保护网卡检测逻辑：不再受 `nekoray-tun` 在网卡列表中的位置影响，通过 `GetAdaptersAddresses` 排除 `nekoray-tun`、断开、虚拟（`IF_TYPE_PROP_VIRTUAL`）和隧道网卡，并按路由与接口综合 metric 选出真实物理上游网卡。
- 修复 `nekoray_core` 在 TUN 模式下的 DNS 死锁：自动识别物理上游网卡 DNS（优先 IPv4，保留 IPv6 zone，过滤回环与 TUN 网段 DNS），将 `172.19.0.2:53` 等 TUN DNS 重写到物理上游 DNS 并经 `underlyingNetDialer` 直连；在 TUN 开启时对域名目标（除 `localhost`）通过 `tunDirectResolver` 解析后再拨号，绕开走 TUN 的系统 `GetAddrInfoW`。
- 修复 `nekobox_core` 非 TUN 实例及 URL 测试实例的 `local` DNS 问题：在实例启动前向 `InterfaceMonitor` 注册默认 TUN 网卡名（Windows / Linux 为 `nekoray-tun`，macOS 为 `utun9`），避免将 Wintun 的 `172.19.0.2:53` 当作上游本地 DNS。
- 修复 Windows `process_path` 区分大小写导致的绕过规则失配：在 `BuildVPNSingBoxConfig` 中通过 `GetFinalPathNameByHandleW` 将 `tunBypassProcessPaths` 规范化为磁盘真实大小写路径并去重。

## 版本与升级

产品版本、Windows 文件属性、内核产品标识及便携包名称同步为 0.4。内核上游版本仍为 wanqiua Xray 26.3.27-matsuri.1 与 sing-box 1.14.0。

便携包为 `NekoRay_BY_WanQiu-0.4-windows-x64.zip`，对应源码包为 `NekoRay_BY_WanQiu-0.4-windows-x64-source.zip`。退出旧程序并备份完整便携目录后，解压本包覆盖程序文件，保留原来的 `config`。

自动更新继续使用本仓库最新稳定发行版，备份旧程序目录、保留配置并重启。0.4 的便携包、对应源码及校验文件在本仓库 `v0.4` 发行页提供。

## 验证范围

新增并通过了 `nekoray_core` Windows TUN 路由与网卡筛选、TUN DNS 识别与重写、`tunDirectResolver` 域名解析与 TCP 多 IP 回退、`localhost` 直通及禁用开关测试；`nekobox_core` 非 TUN 实例默认 TUN 接口注册测试；以及 `core_capabilities` 中 Windows `process_path` 磁盘大小写规范化与去重测试。

全量核心测试、CTest GUI / 能力回归测试、源码清单校验与静态便携包验收均在 0.4 对应提交上完成。具体构建、测试和包校验结果见随包提供的 `NekoRay_BY_WanQiu-0.4-verification.md`。
