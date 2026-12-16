#!/bin/bash
# Runs inside the arm64 image chroot during the Armbian build.
# $1=RELEASE $2=LINUXFAMILY $3=BOARD $4=BUILD_DESKTOP. Files from userpatches/overlay are at /tmp/overlay.
set -euxo pipefail
export DEBIAN_FRONTEND=noninteractive
OV=/tmp/overlay

apt-get update
apt-get install -y --no-install-recommends \
  python3 python3-venv python3-pip ca-certificates curl jq rsync sudo \
  gstreamer1.0-tools gstreamer1.0-plugins-base gstreamer1.0-plugins-good v4l-utils \
  cage chromium seatd libinput-tools fonts-dejavu-core \
  alsa-utils sqlite3 device-tree-compiler mtd-utils btrfs-progs \
  libgomp1 libvulkan1 mesa-vulkan-drivers \
  systemd-resolved

# service user
id violoop >/dev/null 2>&1 || useradd --system --create-home --home-dir /var/lib/violoop \
  --shell /usr/sbin/nologin violoop
usermod -aG video,render,input,plugdev,audio,tty violoop

# runtime bundle (built by tools/package-device.sh) -> /opt/violoop/releases/<ver>
BUNDLE=$(ls "$OV"/violoop-device-*.tar.gz | head -n1)
VER=$(basename "$BUNDLE" .tar.gz | sed 's/^violoop-device-//')
mkdir -p "/opt/violoop/releases/$VER"
tar -xzf "$BUNDLE" -C "/opt/violoop/releases/$VER"
"/opt/violoop/releases/$VER/install.sh"
ln -sfn "/opt/violoop/releases/$VER" /opt/violoop/current
cp -a "/opt/violoop/releases/$VER/os-overlay/." /
chmod 0440 /etc/sudoers.d/violoop
install -m 0644 "$OV/update-pubkey.pem" /etc/violoop/update-pubkey.pem

# device-tree overlays + display mode for the 960x544 AMOLED
mkdir -p /boot/overlay-user
for d in /usr/share/violoop/dt/*.dts; do
  dtc -@ -q -I dts -O dtb -o "/boot/overlay-user/$(basename "$d" .dts).dtbo" "$d"
done
ENV=/boot/armbianEnv.txt
touch "$ENV"
grep -q '^user_overlays=' "$ENV" && sed -i 's/^user_overlays=.*/user_overlays=violoop-hdmirx violoop-usbc-peripheral/' "$ENV" \
  || echo 'user_overlays=violoop-hdmirx violoop-usbc-peripheral' >> "$ENV"
grep -q '^extraargs=' "$ENV" || echo 'extraargs=video=HDMI-A-1:960x544@60 cma=256M' >> "$ENV"

# modules for the gadget
printf 'libcomposite\n' > /etc/modules-load.d/violoop.conf

# services
systemctl enable systemd-networkd violoop-gadget violoop-llm violoop-stt violoopd violoop-kiosk \
  violoop-fan violoop-health.timer violoop-firstboot
systemctl set-default multi-user.target
mkdir -p /var/lib/violoop/{models,kv,frames,updates}
chown -R violoop:violoop /var/lib/violoop /opt/violoop/releases
# prebuilt models dropped into userpatches/overlay/models are baked into the image
if ls "$OV"/models/* >/dev/null 2>&1; then cp "$OV"/models/* /var/lib/violoop/models/; chown violoop: /var/lib/violoop/models/*; fi

# login shell hint
cat > /etc/motd <<'MOTD'
  Violoop OS — status: systemctl status 'violoop*'   logs: journalctl -u violoopd -f
  Move to NVMe: sudo violoop-install-nvme     Models: sudo violoop-models list
MOTD
apt-get clean
