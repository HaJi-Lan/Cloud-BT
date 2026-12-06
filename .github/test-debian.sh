#!/usr/bin/env bash
set -euo pipefail

. /etc/os-release
[[ $ID == debian && $VERSION_ID == 12 ]]
apt-get update
apt-get install -y --no-install-recommends e2fsprogs python3

# Keep the test disk small so admission can be checked without a real download.
truncate -s 256M /var/tmp/cloud-bt-test.img
mkfs.ext4 -q -F /var/tmp/cloud-bt-test.img
mkdir -p /root/Cloud-BT
mount -o loop /var/tmp/cloud-bt-test.img /root/Cloud-BT
rmdir /root/Cloud-BT/lost+found

bash install.sh install 8080 2>&1 | sed '/^面板密码：/d'
systemctl is-active cloud-bt.service cloud-bt-engine.service
systemctl is-enabled cloud-bt.service cloud-bt-engine.service
[[ /root/Cloud-BT -ef /var/lib/cloud-bt/downloads ]]

# The default credentials are generated on installation. Keep them out of logs.
. /etc/cloud-bt/web.env
panel() {
  curl --noproxy '*' -sS --retry 3 --retry-connrefused --max-time 20 --user "$CLOUDBT_USERNAME:$CLOUDBT_PASSWORD" \
    "http://127.0.0.1:8080$1" "${@:2}"
}
panel /api/disk-space --fail | jq -e '.assignable > 0 and .assignable <= .available'

python3 - <<'PY' > /var/tmp/cloud-bt-test.torrent
import sys
size = 512 * 1024 * 1024
piece = 1024 * 1024
pieces = bytes(20 * (size // piece))
info = b'd6:lengthi%de4:name11:ci-test.bin12:piece lengthi%de6:pieces%d:%se' % (size, piece, len(pieces), pieces)
sys.stdout.buffer.write(b'd4:info' + info + b'e')
PY
status=$(panel /api/torrent -H 'X-Cloud-BT: 1' --data-binary @/var/tmp/cloud-bt-test.torrent \
  -o /var/tmp/cloud-bt-test-response -w '%{http_code}')
if [[ $status != 507 ]]; then
  cat /var/tmp/cloud-bt-test-response >&2
  exit 1
fi
panel /api/tasks --fail | jq -e 'length == 1 and .[0].name == "ci-test.bin" and .[0].status == 0'

bash install.sh update-local
bash install.sh restart
panel /api/tasks --fail | jq -e 'length == 1 and .[0].status == 0'

# Force a failure after the installer has switched the panel and HTTPS units.
# The previous panel must still be reachable and the new units must be removed.
sha256sum /usr/local/bin/cloud-bt /etc/systemd/system/cloud-bt.service \
  /etc/systemd/system/cloud-bt-engine.service /root/cloud-bt-install.sh > /var/tmp/cloud-bt-previous.sha256
if bash install.sh install 8081 cloud-bt.invalid 2>&1 | tee /var/tmp/cloud-bt-upgrade.log; then
  printf 'Expected the HTTPS health check to fail for a reserved test domain.\n' >&2
  exit 1
fi
grep -F '正在等待 ACME 签发证书并检查 HTTPS' /var/tmp/cloud-bt-upgrade.log
grep -F '已恢复原 Cloud BT 服务配置' /var/tmp/cloud-bt-upgrade.log
sha256sum --check /var/tmp/cloud-bt-previous.sha256
systemctl is-active cloud-bt.service cloud-bt-engine.service
[[ ! -e /etc/systemd/system/cloud-bt-https.service && ! -e /etc/cloud-bt-https/Caddyfile ]]
panel /api/tasks --fail | jq -e 'length == 1 and .[0].status == 0'

go_toolchain=(/var/cache/cloud-bt/go*/bin/go)
"${go_toolchain[0]}" test -count=1 ./...
