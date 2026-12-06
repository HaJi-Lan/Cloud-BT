#!/usr/bin/env bash
set -Eeuo pipefail

die() {
  printf '%s\n' "$*" >&2
  exit 1
}

trap 'printf "安装在第 %s 行中断。\n" "$LINENO" >&2' ERR

[[ $EUID -eq 0 ]] || die '请使用 sudo bash install.sh 或以 root 运行。'
[[ -r /etc/debian_version ]] && command -v apt-get >/dev/null || die '需要 Debian 系发行版。'
[[ -d /run/systemd/system ]] || die '需要正在运行的 systemd。'

download_dir=/root/Cloud-BT
state=/var/lib/cloud-bt
conf=/etc/cloud-bt
https_conf=/etc/cloud-bt-https
https_unit=cloud-bt-https.service
https_storage=/root/Cloud-BT-ACME
https_state=/var/lib/cloud-bt-acme
legacy_https_state=/var/lib/cloud-bt-https
unit_dir=/etc/systemd/system
service_download_dir=$state/downloads
mount_unit=$(systemd-escape --path --suffix=mount "$service_download_dir")
https_mount_unit=$(systemd-escape --path --suffix=mount "$https_state")
panel_binary=/usr/local/bin/cloud-bt
manager_script=/root/cloud-bt-install.sh

find_source_dir() {
  temp_dir=$(mktemp -d)
  trap 'rm -rf -- "$temp_dir"' EXIT

  source_dir=
  if [[ ${1-} != remote && -f ${BASH_SOURCE[0]-} ]]; then
    source_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
  fi
  if [[ -z $source_dir || ! -f $source_dir/go.mod || ! -f $source_dir/main.go || ! -f $source_dir/web/dist/index.html ]]; then
    command -v curl >/dev/null || die '需要 curl 才能下载 Cloud BT 源码。'
    printf '正在下载 Cloud BT 源码。\n'
    curl -fLsS --retry 3 --connect-timeout 15 --max-time 180 \
      https://codeload.github.com/HaJi-Lan/Cloud-BT/tar.gz/refs/heads/main -o "$temp_dir/source.tar.gz"
    source_dir=$temp_dir/source
    mkdir -- "$source_dir"
    tar -xzf "$temp_dir/source.tar.gz" -C "$source_dir" --strip-components=1
    [[ -f $source_dir/install.sh && -f $source_dir/go.mod && -f $source_dir/main.go && -f $source_dir/web/dist/index.html ]] ||
      die '下载的 Cloud BT 源码不完整。'
  fi
  case $source_dir/ in
    "$download_dir/"*) die "请将安装源码移到 $download_dir 之外，该目录用于存放下载文件。" ;;
  esac
}

update_cloud_bt() {
  [[ -x $panel_binary && -f $unit_dir/cloud-bt.service && -f $unit_dir/cloud-bt-engine.service ]] ||
    die '请先安装 Cloud BT。'
  find_source_dir remote
  bash -n "$source_dir/install.sh"
  bash "$source_dir/install.sh" update-local
}

prepare_panel_build() {
  local version=1.26.11 arch checksum archive toolchain cache=/var/cache/cloud-bt
  case $(dpkg --print-architecture) in
    amd64)
      arch=amd64
      checksum=9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec
      ;;
    arm64)
      arch=arm64
      checksum=6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e
      ;;
    *) die '安装脚本支持 amd64 和 arm64。' ;;
  esac
  umask 077
  install -d -m 0700 "$cache" "$cache/go-build"
  archive="go$version.linux-$arch.tar.gz"
  toolchain="$cache/go$version-linux-$arch"
  if [[ ! -x $toolchain/bin/go ]]; then
    curl -fLsS --retry 3 --connect-timeout 15 --max-time 180 \
      "https://go.dev/dl/$archive" -o "$temp_dir/$archive"
    printf '%s  %s\n' "$checksum" "$temp_dir/$archive" | sha256sum --check --status ||
      die 'Go 安装包 SHA-256 校验失败。'
    # Extract on the cache filesystem and publish the verified toolchain atomically.
    local staging
    staging=$(mktemp -d "$cache/.go-XXXXXXXX")
    if ! tar -xzf "$temp_dir/$archive" -C "$staging" || ! mv -T -- "$staging/go" "$toolchain"; then
      rm -rf -- "$staging"
      die '无法保存 Go 工具链。'
    fi
    rmdir -- "$staging"
  fi
  (
    cd -- "$source_dir"
    CGO_ENABLED=0 GOTOOLCHAIN=local GOWORK=off GOCACHE="$cache/go-build" \
      "$toolchain/bin/go" build -trimpath -o "$temp_dir/cloud-bt" .
  )
}

select_transmission_engine() {
  local candidate installed version=4.1.4 source archive
  local checksum=86e7aa020cdf64826447034bc85f4d3b7c848d8c0891d9dc9b9fddfb2c805d22
  candidate=$(LC_ALL=C apt-cache policy transmission-daemon | sed -n 's/^ *Candidate: //p')
  if [[ -n $candidate && $candidate != '(none)' ]] &&
    dpkg --compare-versions "${candidate#*:}" ge 4.0; then
    installed=$(dpkg-query -W -f='${db:Status-Status}' transmission-daemon 2>/dev/null || true)
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-remove --no-install-recommends transmission-daemon
    if [[ $installed != installed ]]; then
      systemctl disable --now transmission-daemon.service
    fi
    installed=$(dpkg-query -W -f='${Version}' transmission-daemon)
    dpkg --compare-versions "${installed#*:}" ge 4.0 ||
      die 'APT 未安装 Transmission 4.0 或更新版本，请检查软件包锁定状态。'
    engine_binary=/usr/bin/transmission-daemon
    [[ -x $engine_binary ]] || die '无法找到 APT 安装的 Transmission 可执行文件。'
    printf '使用 APT 提供的 Transmission %s。\n' "$installed"
    return
  fi

  engine_binary=/opt/cloud-bt/transmission-$version/transmission-daemon
  printf '当前 APT 候选版本为 %s，使用独立安装的 Transmission %s。\n' "${candidate:-(无)}" "$version"
  if [[ -x $engine_binary ]] && "$engine_binary" --version >/dev/null; then
    return
  fi
  DEBIAN_FRONTEND=noninteractive apt-get install -y --no-remove --no-install-recommends \
    build-essential cmake pkg-config libcurl4-openssl-dev libpsl-dev libssl-dev xz-utils
  source="$temp_dir/transmission-$version"
  archive="$source.tar.xz"
  curl -fLsS --retry 3 --connect-timeout 15 --max-time 180 \
    "https://github.com/transmission/transmission/releases/download/$version/transmission-$version.tar.xz" -o "$archive"
  printf '%s  %s\n' "$checksum" "$archive" | sha256sum --check --status ||
    die 'Transmission 源码包 SHA-256 校验失败。'
  tar -xJf "$archive" -C "$temp_dir"
  cmake -S "$source" -B "$source/build" -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF \
    -DENABLE_GTK=OFF -DENABLE_QT=OFF -DENABLE_MAC=OFF -DENABLE_UTILS=OFF -DENABLE_TESTS=OFF \
    -DENABLE_NLS=OFF -DINSTALL_DOC=OFF -DINSTALL_WEB=OFF -DWITH_SYSTEMD=OFF -DWITH_CRYPTO=openssl
  cmake --build "$source/build" --target transmission-daemon --parallel 2
  "$source/build/daemon/transmission-daemon" --version
  install -d -m 0755 "${engine_binary%/*}"
  install -m 0755 "$source/build/daemon/transmission-daemon" "$engine_binary.new"
  mv -fT -- "$engine_binary.new" "$engine_binary"
}

install_archive_tool() {
  local tool=/usr/local/lib/cloud-bt/7zz
  if [[ ! -x $tool ]]; then
    local packages=(7zip 7zip-rar)
    if ! apt-get -s install --no-remove --no-install-recommends "${packages[@]}" >/dev/null 2>&1; then
      packages=(p7zip-full p7zip-rar)
    fi
    if apt-get -s install --no-remove --no-install-recommends "${packages[@]}" >/dev/null 2>&1; then
      DEBIAN_FRONTEND=noninteractive apt-get install -y --no-remove --no-install-recommends "${packages[@]}"
      return
    fi
  fi

  local suffix checksum archive
  case $(dpkg --print-architecture) in
    amd64)
      suffix=x64
      checksum=2b539cf067b2ad48e1baa5093dbaa8818b73542d1222a0ffde9dc5f2922ea62e
      ;;
    arm64)
      suffix=arm64
      checksum=edcc408aacce77da5223728f2eceb5e9f6dc713b8a9df934ad21e2a7f7560627
      ;;
    *) die '7-Zip 安装支持 amd64 和 arm64。' ;;
  esac
  DEBIAN_FRONTEND=noninteractive apt-get install -y --no-remove --no-install-recommends xz-utils
  archive="$temp_dir/7z2606-linux-$suffix.tar.xz"
  curl -fLsS --retry 3 --connect-timeout 15 --max-time 120 \
    "https://github.com/ip7z/7zip/releases/download/26.06/${archive##*/}" -o "$archive"
  printf '%s  %s\n' "$checksum" "$archive" | sha256sum --check --status ||
    die '7-Zip 安装包 SHA-256 校验失败。'
  tar -xJf "$archive" -C "$temp_dir" 7zz
  "$temp_dir/7zz" i >/dev/null
  install -d -m 0755 "${tool%/*}"
  install -m 0755 "$temp_dir/7zz" "$tool.new"
  mv -fT -- "$tool.new" "$tool"
}

escape_double_quotes() {
  local value=$1
  value=${value//\\/\\\\}
  printf '%s' "${value//\"/\\\"}"
}

validate_panel_credentials() {
  local LC_ALL=C
  [[ $web_username =~ ^[a-zA-Z0-9_.-]{1,64}$ ]] ||
    die '面板账号须为 1–64 位字母、数字、点、下划线或连字符。'
  [[ -n $web_password && ${#web_password} -le 256 && ! $web_password =~ [[:cntrl:]] ]] ||
    die '面板密码须为 1–256 字节，且不能包含控制字符。'
}

read_panel_credentials() {
  web_username=$(sed -n 's/^CLOUDBT_USERNAME=//p' "$conf/web.env")
  web_username=${web_username:-admin}
  web_password=$(sed -n 's/^CLOUDBT_PASSWORD=//p' "$conf/web.env")
  # New passwords use quoted EnvironmentFile syntax. Older installs use bare hex.
  if [[ $web_password == \"*\" ]]; then
    web_password=${web_password:1:-1}
    web_password=$(printf '%s' "$web_password" | sed 's/\\\(["\\]\)/\1/g')
  fi
  validate_panel_credentials
}

prompt_panel_credentials() {
  local username password confirmation
  printf '面板账号（回车使用 %s）：' "$web_username"
  IFS= read -r username || die '未读取到账号。'
  web_username=${username:-$web_username}
  printf '%s' "$1"
  IFS= read -rs password || die '未读取到密码。'
  printf '\n'
  if [[ -n $password ]]; then
    printf '再次输入面板密码：'
    IFS= read -rs confirmation || die '未读取到确认密码。'
    printf '\n'
    [[ $password == "$confirmation" ]] || die '两次输入的密码不一致。'
    web_password=$password
  fi
  validate_panel_credentials
}

print_panel_credentials() {
  printf 'CLOUDBT_USERNAME=%s\nCLOUDBT_PASSWORD="%s"\n' "$web_username" "$(escape_double_quotes "$web_password")"
}

write_panel_auth() {
  read_panel_credentials
  printf 'user = "%s:%s"\n' "$web_username" "$(escape_double_quotes "$web_password")" > "$temp_dir/curl.conf"
}

wait_for_panel() {
  local web_port=$1 attempt
  for attempt in {1..15}; do
    if curl --noproxy '*' --config "$temp_dir/curl.conf" -fsS --connect-timeout 1 --max-time 2 \
      "http://127.0.0.1:$web_port/api/tasks" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  return 1
}

change_panel_login() {
  [[ -x $panel_binary && -f $unit_dir/cloud-bt.service && -f $conf/web.env ]] ||
    die '请先安装 Cloud BT。'
  [[ -t 0 ]] || die '请在终端交互修改面板账号和密码。'
  local web_port web_username web_password
  web_port=$(sed -n 's/^Environment=CLOUDBT_PORT=//p' "$unit_dir/cloud-bt.service")
  [[ -n $web_port ]] || die '无法读取当前面板端口。'
  temp_dir=$(mktemp -d "$conf/.login-XXXXXXXX")
  trap 'rm -rf -- "$temp_dir"' EXIT
  umask 077
  cp -- "$conf/web.env" "$temp_dir/web.env.previous"
  read_panel_credentials
  prompt_panel_credentials '面板密码（回车保留当前密码）：'
  sed '/^CLOUDBT_USERNAME=/d; /^CLOUDBT_PASSWORD=/d' "$temp_dir/web.env.previous" > "$temp_dir/web.env"
  print_panel_credentials >> "$temp_dir/web.env"
  mv -fT -- "$temp_dir/web.env" "$conf/web.env"
  write_panel_auth
  if systemctl restart cloud-bt.service && wait_for_panel "$web_port"; then
    printf '面板登录信息已更新。当前账号为 %s。\n' "$web_username"
    return
  fi
  mv -fT -- "$temp_dir/web.env.previous" "$conf/web.env"
  write_panel_auth
  if systemctl restart cloud-bt.service && wait_for_panel "$web_port"; then
    die '新登录信息未通过检查，已恢复原账号和密码。'
  fi
  die '已恢复原账号和密码，面板尚未通过启动检查，请查看 cloud-bt 服务日志。'
}

deploy_panel_binary() {
  install -m 0755 "$1" "$panel_binary.new" && mv -fT -- "$panel_binary.new" "$panel_binary"
}

upgrade_panel() {
  [[ -x $panel_binary && -f $unit_dir/cloud-bt.service ]] || die '请先安装 Cloud BT。'
  local web_port
  web_port=$(sed -n 's/^Environment=CLOUDBT_PORT=//p' "$unit_dir/cloud-bt.service")
  [[ -n $web_port ]] || die '无法读取当前面板端口。'
  systemctl is-active --quiet cloud-bt-engine.service || die '请先启动 Transmission 下载引擎。'
  find_source_dir
  prepare_panel_build
  write_panel_auth
  wait_for_panel "$web_port" || die '现有面板未通过连接检查，请先恢复服务。'
  cp -- "$panel_binary" "$temp_dir/cloud-bt.previous"
  deploy_panel_binary "$temp_dir/cloud-bt"
  if systemctl restart cloud-bt.service && wait_for_panel "$web_port"; then
    printf '网页面板已升级，Transmission 下载任务继续运行。\n'
    return
  fi
  journalctl -u cloud-bt.service -n 25 --no-pager >&2
  if deploy_panel_binary "$temp_dir/cloud-bt.previous" && systemctl restart cloud-bt.service && wait_for_panel "$web_port"; then
    die '新面板未通过启动检查，已恢复上一版本。'
  fi
  die '新面板未通过启动检查，回滚后服务仍未恢复，请查看日志。'
}

valid_domain() {
  local domain=$1
  local label='[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?'
  [[ ${#domain} -le 253 && $domain =~ ^($label\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$ ]]
}

current_domain() {
  if [[ -f $https_conf/Caddyfile ]]; then
    sed -n 's|^https://\([^ ]*\) {$|\1|p' "$https_conf/Caddyfile"
  fi
}

prepare_https_storage() {
  local directory contents legacy_contents= staging restart_legacy=false
  for directory in "$https_storage" "$https_state" "$legacy_https_state"; do
    [[ ! -L $directory && ( ! -e $directory || -d $directory ) ]] ||
      die "$directory 必须是普通目录。"
  done
  if mountpoint -q -- "$https_state"; then
    [[ $https_state -ef $https_storage ]] || die "$https_state 已挂载其他目录。"
  else
    install -d -m 0755 -o root -g root "$https_state"
    contents=$(find "$https_state" -mindepth 1 -maxdepth 1 -print -quit)
    [[ -z $contents ]] ||
      die "$https_state 已包含文件，无法用作 ACME 挂载点。"
  fi

  contents=
  if [[ -d $https_storage ]]; then
    contents=$(find "$https_storage" -mindepth 1 -maxdepth 1 -print -quit)
  fi
  if [[ -n $contents ]]; then
    [[ $(stat -c '%u' -- "$https_storage") == "$(id -u caddy)" ]] ||
      die "$https_storage 已包含其他文件，请先将它们移出 ACME 目录。"
  elif [[ -d $legacy_https_state ]]; then
    legacy_contents=$(find "$legacy_https_state" -mindepth 1 -maxdepth 1 -print -quit)
  fi
  if [[ -n $legacy_contents ]]; then
    staging=$(mktemp -d -- "$https_storage.XXXXXX")
    if systemctl is-active --quiet "$https_unit"; then
      if ! systemctl stop "$https_unit"; then
        rmdir -- "$staging"
        die '无法停止现有 HTTPS 服务。'
      fi
      restart_legacy=true
    fi
    # Retain the old state until the new storage has been populated.
    if ! cp -a -- "$legacy_https_state/." "$staging/" ||
      ! install -d -m 0700 -o caddy -g caddy "$staging" ||
      ! mv -T -- "$staging" "$https_storage"; then
      rm -rf -- "$staging"
      if [[ $restart_legacy == true ]]; then systemctl start "$https_unit" || true; fi
      die "无法将旧 ACME 数据迁移到 $https_storage。"
    fi
    printf '已将旧 ACME 数据迁移到 %s。\n' "$https_storage"
  fi
  install -d -m 0700 -o caddy -g caddy "$https_storage"
}

install_https() {
  local force_restart=${1:-false} config_changed=false
  cat > "$temp_dir/Caddyfile" <<EOF
{
	admin off
	servers :443 {
		protocols h1 h2
	}
}

https://$domain {
	tls {
		protocols tls1.3
		ca https://acme-v02.api.letsencrypt.org/directory
	}
	encode zstd gzip
	reverse_proxy 127.0.0.1:$web_port
}
EOF
  /usr/bin/caddy validate --config "$temp_dir/Caddyfile" --adapter caddyfile
  cat > "$temp_dir/$https_mount_unit" <<EOF
[Unit]
Description=Cloud BT ACME storage
RequiresMountsFor=$https_storage

[Mount]
What=$https_storage
Where=$https_state
Type=none
Options=bind
EOF
  cat > "$temp_dir/$https_unit" <<EOF
[Unit]
Description=Cloud BT HTTPS (Caddy)
Wants=network-online.target cloud-bt.service
After=network-online.target cloud-bt.service
RequiresMountsFor=$https_state

[Service]
User=caddy
Group=caddy
ExecStart=/usr/bin/caddy run --config $https_conf/Caddyfile --adapter caddyfile
Environment=XDG_DATA_HOME=$https_state
Environment=XDG_CONFIG_HOME=$https_state
UMask=0077
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=$https_state
PrivateTmp=true
Restart=on-failure
RestartSec=2s

[Install]
WantedBy=multi-user.target
EOF
  prepare_https_storage
  if ! cmp -s "$temp_dir/Caddyfile" "$https_conf/Caddyfile" ||
    ! cmp -s "$temp_dir/$https_unit" "$unit_dir/$https_unit" ||
    ! cmp -s "$temp_dir/$https_mount_unit" "$unit_dir/$https_mount_unit"; then
    install -d -m 0750 -o root -g caddy "$https_conf"
    install -m 0640 -o root -g caddy "$temp_dir/Caddyfile" "$https_conf/Caddyfile"
    install -m 0644 "$temp_dir/$https_unit" "$temp_dir/$https_mount_unit" "$unit_dir/"
    systemctl daemon-reload
    config_changed=true
  fi
  systemctl enable "$https_unit"
  local action=start
  if [[ $config_changed == true || $force_restart == true ]]; then action=restart; fi
  if ! systemctl "$action" "$https_unit"; then
    journalctl -u "$https_unit" -n 25 --no-pager >&2
    die 'HTTPS 服务启动失败，请根据日志检查 TCP 80 和 443 端口。'
  fi
}

wait_for_https() {
  printf '正在等待 ACME 签发证书并检查 HTTPS…\n'
  local attempt http_version
  for attempt in {1..30}; do
    if http_version=$(curl --noproxy '*' --resolve "$domain:443:127.0.0.1" --config "$temp_dir/curl.conf" \
      --http2 --tlsv1.3 --tls-max 1.3 -fsS --connect-timeout 1 --max-time 2 \
      -o /dev/null -w '%{http_version}' "https://$domain/api/tasks" 2>/dev/null) && [[ $http_version == 2 ]]; then
      return
    fi
    if ! systemctl is-active --quiet "$https_unit"; then
      break
    fi
    sleep 1
  done
  journalctl -u "$https_unit" -n 25 --no-pager >&2
  die "HTTPS 尚未通过检查。请检查 $domain 的 DNS 和公网 TCP 80、443，再查看 HTTPS 服务日志。"
}

snapshot_installation() {
  local file unit
  upgrade_files=("$panel_binary" "$manager_script" "$conf/web.env" "$https_conf/Caddyfile")
  upgrade_services=(cloud-bt-engine.service cloud-bt.service "$https_unit")
  upgrade_mounts=("$mount_unit" "$https_mount_unit")
  upgrade_units=("${upgrade_services[@]}" "${upgrade_mounts[@]}")
  for unit in "${upgrade_units[@]}"; do
    upgrade_files+=("$unit_dir/$unit")
    if systemctl is-active --quiet "$unit"; then upgrade_active[$unit]=yes; fi
    if systemctl is-enabled --quiet "$unit"; then upgrade_enabled[$unit]=yes; fi
  done
  mkdir -m 0700 -- "$temp_dir/previous"
  for file in "${upgrade_files[@]}"; do
    if [[ -e $file || -L $file ]]; then
      (cd / && cp -a --parents -- "${file#/}" "$temp_dir/previous/")
    fi
  done
}

rollback_installation() {
  local file unit backup failed=0
  for unit in "$https_unit" cloud-bt.service cloud-bt-engine.service; do
    if systemctl is-active --quiet "$unit" || systemctl is-failed --quiet "$unit"; then
      systemctl stop "$unit" || failed=1
    fi
    if [[ -f $unit_dir/$unit ]]; then systemctl disable "$unit" || failed=1; fi
  done
  for unit in "${upgrade_mounts[@]}"; do
    if [[ ${upgrade_active[$unit]-} != yes ]] && systemctl is-active --quiet "$unit"; then
      systemctl stop "$unit" || failed=1
    fi
  done
  if [[ $upgrade_moved_downloads == yes ]]; then
    if mountpoint -q -- "$service_download_dir" ||
      { [[ -d $service_download_dir ]] && ! rmdir -- "$service_download_dir"; } ||
      ! mv -T -- "$download_dir" "$service_download_dir"; then
      printf '无法恢复旧下载目录。文件位于 %s。\n' "$download_dir" >&2
      failed=1
    fi
  fi
  if [[ -f $temp_dir/settings.previous ]]; then
    cp -a -- "$temp_dir/settings.previous" "$state/transmission/settings.json" || failed=1
  fi
  for file in "${upgrade_files[@]}"; do
    backup="$temp_dir/previous$file"
    if [[ -e $backup || -L $backup ]]; then
      rm -f -- "$file" && cp -a -- "$backup" "$file" || failed=1
    else
      rm -f -- "$file" || failed=1
    fi
  done
  systemctl daemon-reload || failed=1
  for unit in "${upgrade_units[@]}"; do
    if [[ ${upgrade_enabled[$unit]-} == yes ]]; then systemctl enable "$unit" || failed=1; fi
    if [[ ${upgrade_active[$unit]-} == yes ]]; then systemctl start "$unit" || failed=1; fi
  done
  if [[ ${upgrade_active[cloud-bt.service]-} == yes ]]; then
    local old_port
    old_port=$(sed -n 's/^Environment=CLOUDBT_PORT=//p' "$unit_dir/cloud-bt.service")
    if [[ -z $old_port ]]; then
      failed=1
    else
      # Credential parsing can call die, so isolate the health check.
      (write_panel_auth && wait_for_panel "$old_port") || failed=1
    fi
  fi
  if [[ ${upgrade_active[$https_unit]-} == yes ]]; then
    local domain
    domain=$(current_domain)
    if [[ -z $domain ]] || ! (wait_for_https); then failed=1; fi
  fi
  if ((failed)); then
    printf 'Cloud BT 回滚未完全成功。继续排查时可使用备份 %s。\n' "$temp_dir" >&2
    return 1
  fi
  printf '已恢复原 Cloud BT 服务配置。APT 软件包升级已保留。\n' >&2
}

finish_installation() {
  local status=$1
  trap - EXIT INT TERM
  if ((status)) && [[ $upgrade_rollback == yes ]]; then
    rollback_installation || exit "$status"
  fi
  rm -rf -- "$temp_dir"
  exit "$status"
}

restart_cloud_bt() {
  [[ -f $unit_dir/cloud-bt.service && -f $unit_dir/cloud-bt-engine.service ]] || die '请先安装 Cloud BT。'
  local unit services=(cloud-bt-engine.service cloud-bt.service)
  if [[ -f $unit_dir/$https_unit ]]; then
    services+=("$https_unit")
  fi
  systemctl restart "${services[@]}"
  for unit in "${services[@]}"; do
    systemctl is-active --quiet "$unit" || die "$unit 未成功重启。"
  done
  printf 'Cloud BT 服务已重启。\n'
}

uninstall_cloud_bt() {
  local services=() unit
  for unit in "$https_unit" cloud-bt.service cloud-bt-engine.service; do
    if [[ -f $unit_dir/$unit ]]; then
      services+=("$unit")
    fi
  done
  if ((${#services[@]})); then
    systemctl disable --now "${services[@]}"
  fi
  for unit in "$https_mount_unit" "$mount_unit"; do
    if [[ -f $unit_dir/$unit ]]; then
      systemctl stop "$unit"
    fi
  done
  rm -f -- "$unit_dir/$https_unit" "$unit_dir/cloud-bt.service" "$unit_dir/cloud-bt-engine.service" \
    "$unit_dir/$https_mount_unit" "$unit_dir/$mount_unit" "$panel_binary"
  systemctl daemon-reload
  printf 'Cloud BT 已卸载。下载文件、任务、设置及证书可在重新安装时继续使用。\n'
}

install_cloud_bt() {
  local mode=$1
  shift
  local web_port=${1-} domain=${2-} previous_domain updating=false
  local engine_binary caddy_installed rpc_password web_username web_password show_password=false
  local packages=(ca-certificates curl ffmpeg jq openssl)
  if [[ $mode == update ]]; then
    updating=true
    [[ -x $panel_binary && -f $unit_dir/cloud-bt.service && -f $unit_dir/cloud-bt-engine.service ]] ||
      die '请先安装 Cloud BT。'
    web_port=$(sed -n 's/^Environment=CLOUDBT_PORT=//p' "$unit_dir/cloud-bt.service")
    [[ -n $web_port ]] || die '无法读取当前面板端口。'
  fi
  if [[ -z $web_port && -f $unit_dir/cloud-bt.service ]]; then
    web_port=$(sed -n 's/^Environment=CLOUDBT_PORT=//p' "$unit_dir/cloud-bt.service")
  fi
  web_port=${web_port:-8080}
  [[ $web_port =~ ^[1-9][0-9]{0,4}$ ]] && (( web_port > 1023 && web_port <= 65535 )) ||
    die '网页端口应在 1024–65535 之间。'
  rpc_port=19091
  peer_port=51415
  [[ $web_port != "$rpc_port" && $web_port != "$peer_port" ]] || die '网页端口与下载服务端口冲突。'

  previous_domain=$(current_domain)
  if [[ $updating == false && -z $domain && $# -lt 2 && -t 0 ]]; then
    if [[ -n $previous_domain ]]; then
      printf '输入 HTTPS 域名，直接回车继续使用 %s。\n' "$previous_domain"
    else
      printf '输入已解析到本服务器的域名以启用 HTTPS，直接回车使用 SSH 隧道。\n'
    fi
    read -r domain || die '未读取到域名输入。'
  fi
  domain=${domain:-$previous_domain}
  domain=${domain,,}
  domain=${domain%.}
  if [[ -n $domain ]]; then
    valid_domain "$domain" || die '请输入有效的完整域名，例如 bt.example.com。'
    printf 'HTTPS 域名为 %s，请将 DNS 指向本服务器，并开放公网 TCP 80 和 443。\n' "$domain"
  fi
  if [[ -z $domain && -f $unit_dir/$https_unit ]]; then
    die '现有 HTTPS 配置缺少域名，请运行安装并输入域名。'
  fi

  printf '正在刷新 APT 软件源并升级系统软件包。\n'
  apt-get update -o APT::Update::Error-Mode=any
  DEBIAN_FRONTEND=noninteractive apt-get -y -o Dpkg::Options::=--force-confold upgrade
  if [[ -n $domain ]]; then
    caddy_installed=$(dpkg-query -W -f='${db:Status-Status}' caddy 2>/dev/null || true)
    packages+=(caddy)
  fi
  DEBIAN_FRONTEND=noninteractive apt-get install -y --no-remove --no-install-recommends "${packages[@]}"
  if [[ -n $domain && $caddy_installed != installed ]]; then
    systemctl disable --now caddy.service
  fi
  find_source_dir
  if [[ ! -e $conf/web.env ]]; then
    local generated_password
    web_username=admin
    generated_password=$(openssl rand -hex 24)
    web_password=$generated_password
    rpc_password=$(openssl rand -hex 24)
    if [[ -t 0 ]]; then
      prompt_panel_credentials '面板密码（回车自动生成）：'
    fi
    if [[ $web_password == "$generated_password" ]]; then
      show_password=true
    fi
    umask 077
    print_panel_credentials > "$temp_dir/web.env"
    printf 'CLOUDBT_RPC_PASSWORD=%s\n' "$rpc_password" >> "$temp_dir/web.env"
  fi
  select_transmission_engine
  install_archive_tool
  prepare_panel_build

  if [[ -x $panel_binary && -f $unit_dir/cloud-bt.service ]]; then
    snapshot_installation
    upgrade_rollback=yes
    trap 'finish_installation $?' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
  fi

  if ! id cloud-bt >/dev/null 2>&1; then
    useradd --system --user-group --home-dir "$state" --shell /usr/sbin/nologin cloud-bt
  fi
  install -d -m 0700 "$conf"
  install -d -m 0750 -o root -g cloud-bt "$state"
  install -d -m 0750 -o cloud-bt -g cloud-bt "$state/transmission"
  install -d -m 0700 -o cloud-bt -g cloud-bt "$state/panel"

  if [[ -f $temp_dir/web.env ]]; then
    install -m 0600 "$temp_dir/web.env" "$conf/web.env"
  fi
  read_panel_credentials
  rpc_password=$(sed -n 's/^CLOUDBT_RPC_PASSWORD=//p' "$conf/web.env")
  [[ $rpc_password =~ ^[a-f0-9]{48}$ ]] ||
    die '请检查 /etc/cloud-bt/web.env 中的 Transmission RPC 密码。'

  if [[ ! -e $state/transmission/settings.json ]]; then
    cat > "$temp_dir/settings.json" <<EOF
{
  "download-dir": "$service_download_dir",
  "incomplete-dir-enabled": false,
  "preallocation": 2,
  "peer-port": $peer_port,
  "peer-port-random-on-start": false,
  "port-forwarding-enabled": false,
  "start-added-torrents": true,
  "rpc-enabled": true,
  "rpc-bind-address": "127.0.0.1",
  "rpc-port": $rpc_port,
  "rpc-url": "/transmission/",
  "rpc-authentication-required": true,
  "rpc-username": "cloud-bt",
  "rpc-password": "$rpc_password",
  "rpc-whitelist-enabled": true,
  "rpc-whitelist": "127.0.0.1",
  "rpc-host-whitelist-enabled": true
}
EOF
    install -m 0600 -o cloud-bt -g cloud-bt "$temp_dir/settings.json" "$state/transmission/settings.json"
  fi

  cat > "$temp_dir/$mount_unit" <<EOF
[Unit]
Description=Cloud BT download storage
RequiresMountsFor=$download_dir

[Mount]
What=$download_dir
Where=$service_download_dir
Type=none
Options=bind
EOF

  cat > "$temp_dir/cloud-bt-engine.service" <<EOF
[Unit]
Description=Cloud BT Transmission Engine
After=network.target
RequiresMountsFor=$service_download_dir

[Service]
User=cloud-bt
Group=cloud-bt
UMask=0077
ExecStart=$engine_binary --foreground --no-incomplete-dir --config-dir $state/transmission
Restart=on-failure
RestartSec=2s
TimeoutStopSec=60s
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=$state/transmission $service_download_dir

[Install]
WantedBy=multi-user.target
EOF

  cat > "$temp_dir/cloud-bt.service" <<EOF
[Unit]
Description=Cloud BT Web Panel
Wants=cloud-bt-engine.service
After=cloud-bt-engine.service
RequiresMountsFor=$service_download_dir

[Service]
User=cloud-bt
Group=cloud-bt
EnvironmentFile=$conf/web.env
Environment=CLOUDBT_PORT=$web_port
Environment=CLOUDBT_RPC_PORT=$rpc_port
Environment=CLOUDBT_DOWNLOAD_DIR=$service_download_dir
ExecStart=/usr/local/bin/cloud-bt
Restart=on-failure
RestartSec=2s
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=$state/panel $service_download_dir/解压 $service_download_dir/视频解析

[Install]
WantedBy=multi-user.target
EOF

  for directory in "$download_dir" "$service_download_dir"; do
    [[ ! -L $directory && ( ! -e $directory || -d $directory ) ]] ||
      die "$directory 必须是普通目录。"
  done

  if mountpoint -q -- "$service_download_dir"; then
    [[ $service_download_dir -ef $download_dir ]] || die "$service_download_dir 已挂载其他目录。"
  else
    destination_contents=
    if [[ -d $download_dir ]]; then
      destination_contents=$(find "$download_dir" -mindepth 1 -maxdepth 1 -print -quit)
      if [[ -n $destination_contents && $(stat -c '%u' -- "$download_dir") != "$(id -u cloud-bt)" ]]; then
        die "$download_dir 已包含其他文件，请先将它们移出下载目录。"
      fi
    fi

    # Stop old services before inspecting and moving the download tree.
    old_services=false
    if [[ -f $unit_dir/cloud-bt-engine.service ]]; then
      systemctl stop cloud-bt.service cloud-bt-engine.service
      old_services=true
    fi
    source_contents=
    if [[ -d $service_download_dir ]]; then
      source_contents=$(find "$service_download_dir" -mindepth 1 -maxdepth 1 -print -quit)
    fi
    if [[ -n $source_contents ]]; then
      if [[ -n $destination_contents ]] || ! mv -T -- "$service_download_dir" "$download_dir"; then
        if [[ $old_services == true ]]; then
          systemctl start cloud-bt-engine.service cloud-bt.service || true
        fi
        die "无法将旧下载目录迁移到 $download_dir，请检查目标目录及剩余磁盘空间。"
      fi
      upgrade_moved_downloads=yes
    fi
    install -d -m 0750 -o cloud-bt -g cloud-bt "$download_dir"
    install -d -m 0755 -o root -g root "$service_download_dir"
  fi

  [[ ! -L $download_dir/解压 && ( ! -e $download_dir/解压 || -d $download_dir/解压 ) ]] ||
    die "$download_dir/解压 必须是普通目录。"
  install -d -m 0750 -o cloud-bt -g cloud-bt "$download_dir/解压"
  [[ ! -L $download_dir/视频解析 && ( ! -e $download_dir/视频解析 || -d $download_dir/视频解析 ) ]] ||
    die "$download_dir/视频解析 必须是普通目录。"
  install -d -m 0750 -o cloud-bt -g cloud-bt "$download_dir/视频解析"

  install -d -m 0755 /usr/local/bin
  local engine_action=start
  if ! cmp -s "$temp_dir/cloud-bt-engine.service" "$unit_dir/cloud-bt-engine.service"; then
    engine_action=restart
  elif [[ $updating == true ]]; then
    engine_action=restart
  fi
  install -m 0644 "$temp_dir/cloud-bt-engine.service" "$temp_dir/cloud-bt.service" "$temp_dir/$mount_unit" "$unit_dir/"
  systemctl daemon-reload
  systemctl start "$mount_unit"
  [[ $service_download_dir -ef $download_dir ]] || die "下载目录挂载未指向 $download_dir。"
  systemctl enable cloud-bt-engine.service cloud-bt.service

  write_panel_auth
  if ! jq -e '.preallocation == 2' "$state/transmission/settings.json" >/dev/null; then
    if systemctl is-active --quiet cloud-bt-engine.service; then
      systemctl stop cloud-bt-engine.service
    fi
    if [[ $upgrade_rollback == yes ]]; then
      cp -a -- "$state/transmission/settings.json" "$temp_dir/settings.previous"
    fi
    jq '.preallocation = 2' "$state/transmission/settings.json" > "$temp_dir/settings-preallocation.json"
    install -m 0600 -o cloud-bt -g cloud-bt "$temp_dir/settings-preallocation.json" "$state/transmission/settings.json"
  fi
  if ! systemctl "$engine_action" cloud-bt-engine.service ||
    ! deploy_panel_binary "$temp_dir/cloud-bt" ||
    ! systemctl restart cloud-bt.service || ! wait_for_panel "$web_port"; then
    journalctl -u cloud-bt -u cloud-bt-engine -n 25 --no-pager >&2 || true
    die '服务未通过启动检查，请根据日志排查。'
  fi

  if [[ -n $domain ]]; then
    install_https "$updating"
    wait_for_https
  fi
  if [[ $updating == true ]]; then
    local staged_manager
    staged_manager=$(mktemp -- "$manager_script.XXXXXX")
    if ! install -m 0755 -- "$source_dir/install.sh" "$staged_manager" ||
      ! mv -fT -- "$staged_manager" "$manager_script"; then
      rm -f -- "$staged_manager"
      die '无法更新管理脚本。'
    fi
    upgrade_rollback=no
    printf '\nCloud BT 全部组件已更新。管理脚本位于 %s。\n' "$manager_script"
    return
  fi
  upgrade_rollback=no
  printf '\nCloud BT 已启动。\n'
  printf '面板账号：%s\n' "$web_username"
  if [[ $show_password == true ]]; then
    printf '面板密码：%s\n' "$web_password"
  fi
  printf '下载目录：%s\n' "$download_dir"
  if [[ -n $domain ]]; then
    printf '浏览器打开 https://%s/ 。\n' "$domain"
  else
    printf '在本地电脑执行：ssh -N -o ExitOnForwardFailure=yes -L %s:127.0.0.1:%s 用户名@服务器IP\n' "$web_port" "$web_port"
    printf '保持 SSH 连接，浏览器打开 http://127.0.0.1:%s/ 。\n' "$web_port"
  fi
}

upgrade_rollback=no
upgrade_moved_downloads=no
declare -A upgrade_active=() upgrade_enabled=()

action=${1-}
if [[ -z $action ]]; then
  printf '1. 安装脚本\n2. 卸载脚本\n3. 重启脚本\n4. 仅升级网页面板\n5. 更新全部组件\n6. 修改面板账号和密码\n请选择 [1-6]：'
  read -r action || die '未读取到菜单选项。'
else
  shift
fi

if [[ $action == 5 || $action == update ]]; then
  [[ $# -eq 0 ]] || die '用法：bash install.sh update'
  update_cloud_bt
  exit
fi

exec 9>/run/lock/cloud-bt-install.lock
flock -n 9 || die '已有 Cloud BT 管理操作正在运行。'
case $action in
  1|install)
    [[ $# -le 2 ]] || die '用法：sudo bash install.sh install [网页端口] [域名]'
    install_cloud_bt install "$@"
    ;;
  2|uninstall)
    [[ $# -eq 0 ]] || die '用法：sudo bash install.sh uninstall'
    uninstall_cloud_bt
    ;;
  3|restart)
    [[ $# -eq 0 ]] || die '用法：sudo bash install.sh restart'
    restart_cloud_bt
    ;;
  4|upgrade)
    [[ $# -eq 0 ]] || die '用法：sudo bash install.sh upgrade'
    upgrade_panel
    ;;
  6|credentials)
    [[ $# -eq 0 ]] || die '用法：bash install.sh credentials'
    change_panel_login
    ;;
  update-local)
    [[ $# -eq 0 ]] || die '用法：bash install.sh update'
    install_cloud_bt update
    ;;
  *)
    if [[ $action =~ ^[1-9][0-9]{3,4}$ && $# -eq 0 ]]; then
      install_cloud_bt install "$action"
    else
      die '请选择菜单中的 1 到 6。'
    fi
    ;;
esac
