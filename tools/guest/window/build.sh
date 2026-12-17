#!/bin/sh
set -eu
root=/data/window-root
apk --no-cache --no-network --repositories-file /dev/null -X /packages/main -X /packages/community add erofs-utils librime-tools
cp -a /run/kw-lower/kw/distro "$root"
printf '%s\n' /packages/main /packages/community > "$root/etc/apk/repositories"
mount -o bind /dev "$root/dev"
mount -o bind /proc "$root/proc"
apk --root "$root" --no-cache --no-network add $(cat /window/packages)
umount "$root/proc"
umount "$root/dev"
sed -i 's|^/packages|https://dl-cdn.alpinelinux.org/alpine/v3.24|' "$root/etc/apk/repositories"

cd "$root"
apk --no-network --repositories-file /dev/null --root "$root" info -v | sort > /out/window-packages.txt
mkdir -p usr/lib/kw usr/lib/firefox/distribution/extensions
tar -xzf /packages/wlandr-link-linux-arm64.tar.gz -C usr/lib/kw wlandr
tar -xzf /packages/mesa-wayland.tar.gz
echo '/run/kw-gpu/lib:/lib:/usr/local/lib:/usr/lib' > etc/ld-musl-aarch64.path
cp /packages/zh-CN.xpi usr/lib/firefox/distribution/extensions/langpack-zh-CN@firefox.mozilla.org.xpi
echo '{"policies":{"RequestedLocales":["zh-CN"],"OverrideFirstRunPage":""}}' > usr/lib/firefox/distribution/policies.json
# Keep the first launch on the requested page even when offline.
echo 'pref("datareporting.policy.firstRunURL", "");' > usr/lib/firefox/browser/defaults/preferences/window.js

mkdir -p etc/xdg/labwc usr/local/bin
cp /window/foot.ini etc/xdg/foot/
cp /window/labwc/* etc/xdg/labwc/
cp /window/window-* usr/local/bin/
chmod +x usr/local/bin/window-*

rime="$root/home/user/.local/share/fcitx5/rime"
mkdir -p home/user/.config/fcitx5 "$rime"
cp /window/profile home/user/.config/fcitx5/
echo 'var: {previously_selected_schema: luna_pinyin_simp}' > "$rime/user.yaml"
echo 'patch: {schema_list: [{schema: luna_pinyin_simp}]}' > "$rime/default.custom.yaml"
rime_deployer --build "$rime" "$root/usr/share/rime-data" "$rime/build"
{
    echo 'distribution_code_name: fcitx-rime'
    sed -n 's/^fcitx5-rime-\([0-9.]*\)-r.*$/distribution_version: \1/p
            s/^librime-\([0-9.]*\)-r.*$/rime_version: \1/p' /out/window-packages.txt
} > etc/xdg/labwc/rime-installation.yaml
chown -R user:user home/user/.local home/user/.config

echo alpinewindow > usr/lib/kw-distro
version=$(sha256sum /out/window-packages.txt /packages/mesa-wayland.tar.gz /window/*.* /window/window-* /window/labwc/* /window/profile | sha256sum)
echo "window-$(echo "$version" | cut -c1-16)" > usr/lib/kw-image
mkfs.erofs -L kwroot -zlz4 -T0 --quiet /data/window.erofs "$root"
cp /data/window.erofs /out/window.erofs
