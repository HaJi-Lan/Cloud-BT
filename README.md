# Cloud BT

通过浏览器提交磁力链接或上传 `.torrent` 文件，让 Debian 服务器后台下载。Go 提供中文管理页，Transmission 负责 BT 下载和任务恢复。

## 一键安装


```bash
curl -fsSLo /root/cloud-bt-install.sh https://raw.githubusercontent.com/HaJi-Lan/Cloud-BT/main/install.sh && bash /root/cloud-bt-install.sh install
```

脚本会直接进入安装流程并下载完整源码。看到 HTTPS 提示时，输入已解析到服务器的域名，或直接回车使用 SSH 隧道。

安装后可运行 `bash /root/cloud-bt-install.sh` 打开管理菜单。若服务器上已有完整源码，在源码目录运行 `bash install.sh` 也可打开菜单。

菜单提供「安装脚本」「卸载脚本」「重启脚本」「仅升级网页面板」「更新全部组件」「修改面板账号和密码」六个选项。

- 安装时，可输入已解析到服务器的完整域名，例如 `bt.example.com`。脚本先执行 `apt-get update` 和 `apt-get upgrade`，随后通过 APT 安装 FFmpeg 和 HTTPS 所需的 Caddy，并从 Go 官方站点获取经 SHA-256 校验的编译器。
- 卸载会停止服务并移除程序。下载文件、任务、设置和证书会保留下来，可在重新安装时继续使用。
- 重启会重启下载引擎、面板以及已配置的 HTTPS 服务。
- 仅升级网页面板时，在更新后的源码目录运行 `bash install.sh upgrade`。脚本复用已校验的 Go 工具链，只重启面板，Transmission 会继续下载。启动检查失败时会尝试恢复上一版本。

默认的面板内部端口是 `8080`。自动化安装可指定内部端口和域名。

```bash
bash install.sh install 8080 bt.example.com
```

## 更新全部组件

在 root 终端运行 `bash /root/cloud-bt-install.sh update`，也可以打开管理菜单选择 `5`。如果服务器上的旧脚本没有选项 `5`，第一次更新请运行这一行。

```bash
curl -fsSLo /root/cloud-bt-install.sh https://raw.githubusercontent.com/HaJi-Lan/Cloud-BT/main/install.sh && bash /root/cloud-bt-install.sh update
```

更新会从 GitHub 获取新版管理脚本和源码，使用该版本指定的 Go 工具链重新构建网页面板，执行 `apt-get update` 和 `apt-get upgrade`，并更新 FFmpeg、OpenSSL、curl、CA 证书及启用 HTTPS 时使用的 Caddy。下载任务、文件、面板设置、域名和 ACME 数据会继续使用。服务会短暂重启，面板启动检查失败时会尝试恢复旧版面板。

安装和更新都会检测 APT 的 Transmission 候选版本。候选版本达到 4.0 时使用系统软件包。候选版本低于 4.0 或缺失时，脚本会校验并编译 Transmission 官方 4.1.4 源码，安装到 `/opt/cloud-bt/` 下的独立目录。两种方式都沿用 Cloud BT 的任务和配置目录。

## 打开面板

### 使用 HTTPS 域名

安装前将域名的 A 或 AAAA 记录指向服务器，并确保 Caddy 可使用公网 TCP 80、443 端口。Caddy 通过 ACME 向 Let's Encrypt 申请和自动续期证书，HTTP 会跳转到 HTTPS。站点使用 TLS 1.3，支持 HTTP/2（h2）。通过域名访问面板、下载文件和预览视频时都可断开 SSH。

ACME 证书、私钥和账户数据保存在 `/root/Cloud-BT-ACME`，卸载后仍会保留。已有 HTTPS 部署重新运行一键安装命令时，会将 `/var/lib/cloud-bt-https` 的旧数据迁移过去，并保留旧目录作为备份。

浏览器仍可能按文件类型或安全检测结果提示风险。

### 使用 SSH 隧道

首次安装时可留空域名。面板与 Transmission RPC 均监听服务器回环地址。可在自己的电脑上执行下面的命令，将 `你的SSH用户` 和 `服务器IP` 换成实际值。

```bash
ssh -N -o ExitOnForwardFailure=yes -L 8080:127.0.0.1:8080 你的SSH用户@服务器IP
```

保持 SSH 连接，在浏览器打开 `http://127.0.0.1:8080/`。断开隧道后，服务器上的下载任务会继续运行。

### 登录

首次交互安装可设置面板账号和密码。账号留空使用 `admin`，密码留空则由脚本随机生成，并在安装完成后显示。账号支持 1–64 位英文字母、数字、点、下划线和连字符。密码输入时隐藏，自定义密码需输入两次。

已安装的用户可在 root 终端选择菜单第 6 项，也可以直接运行以下命令。

```bash
bash /root/cloud-bt-install.sh credentials
```

修改时，留空的项目会继续使用当前值。修改生效后用新的登录信息打开网页。旧版安装可先更新全部组件，再修改账号和密码。

## 下载与管理

- 粘贴 `magnet:?` 链接，或上传不超过 8 MiB 的种子文件。
- 网页显示进度、状态和上下行速度，支持暂停、继续和移除任务。
- 首页显示下载文件所在磁盘的可用容量和总容量。可用容量低于 1 GiB 或低于总容量的 5% 时会提示空间不足。
- 在任务的「文件」中点击「下载」，即可把已完成的文件保存到自己的电脑。
- 服务器上的下载文件保存在 `/root/Cloud-BT`。升级时，安装脚本会将旧下载目录的文件迁到这里。迁移已有文件时，目标目录需要为空，以免覆盖同名文件。移除任务会保留服务器上的文件。
- 下载首页显示 Transmission 当前的 BT 监听端口。首次启动沿用现有端口，之后按北京时间每天更换一次，重启会恢复当天端口。新端口从 `49152–65535` 中选择，供 TCP 和 UDP 共用。如需入站连接，防火墙和端口转发规则需覆盖实际使用的端口。可通过 `CLOUDBT_TIMEZONE` 环境变量更改轮换时区。

## 视频预览

打开任务的「文件」，在已完成的视频旁点击「预览」。浏览器支持的 MP4、WebM 等视频可直接播放和拖动进度。预览 MKV、MOV、AVI、TS、WMV 等格式时，FFprobe 先检查音视频编码，FFmpeg 将兼容的轨道直接封装为 MP4，其余轨道转换为 H.264 或 AAC。换封装后如果播放失败，面板会尝试完整转码。流式预览的进度受已缓冲范围限制。

## 传输设置

从主页面右上角进入「传输」，可以设置公用 DHT、协议加密模式和 uTP。反吸血保护使用 Transmission 的 IP 屏蔽规则，首次开启时会获取 `qianbinbin/transmission-block` 的 IPv4 列表，已有的引擎规则优先使用。

## Tracker 设置

从主页面右上角进入「Tracker 设置」。在「Tracker 服务器列表」里可手动填写 HTTP、HTTPS 或 UDP 地址，每行一个地址，空行分组。

「订阅列表」接受可通过公网访问的 HTTP 或 HTTPS 纯文本地址，每行一个 Tracker。点击「立即更新」可刷新全部订阅。服务每隔一分钟检查订阅，距离上次尝试已满 24 小时便自动更新，无需保持网页打开。更新成功后会在订阅下显示已获取的地址，失败时继续使用上一次成功的结果。

手动地址和订阅地址会合并去重，并应用到现有和新建的公开任务。私有种子使用其原有 Tracker。应用全局 Tracker 需要 Transmission 4.0 或更新版本。

## 运行状态

服务器需运行 systemd。安装脚本会注册服务并设置开机自启，退出 root 会话或断开 SSH 后，服务器上的下载任务会继续运行。

查看状态与日志

```bash
sudo systemctl status cloud-bt cloud-bt-engine
sudo journalctl -u cloud-bt -u cloud-bt-engine -f
```

使用域名时，可查看 HTTPS 服务和证书签发日志。

```bash
sudo journalctl -u cloud-bt-https -n 50 --no-pager
```
