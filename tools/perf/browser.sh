# Both SDKs run the same guest-side Wayland compositor and browser.
set -eu
export XDG_RUNTIME_DIR=/tmp/bench-wl
export WLR_BACKENDS=headless WLR_HEADLESS_OUTPUTS=1 WLR_RENDERER=pixman
export LANG=zh_CN.UTF-8 LANGUAGE=zh_CN LABWC_UPDATE_ACTIVATION_ENV=1
export MOZ_ENABLE_WAYLAND=1 GDK_BACKEND=wayland GSK_RENDERER=cairo
mkdir -m700 "$XDG_RUNTIME_DIR"
cat >/tmp/bench.html <<'HTML'
<!-- browser.html -->
<script type="module">
const frames = {};
function notify(title, color) {
  const start = performance.now();
  requestAnimationFrame(() => {
    if (document.querySelectorAll("span").length !== 1000) throw Error("DOM");
    if (getComputedStyle(document.body).backgroundColor !== color) throw Error(title);
    frames[title] = Math.round(performance.now() - start);
    document.title = title;
  });
}
requestAnimationFrame(() => notify("ReadyForInput", "rgb(54, 215, 148)"));
addEventListener("pointermove", event => {
  if (document.title === "ReadyForInput" && event.movementX) document.title = "PointerReady";
});
addEventListener("click", () => {
  if (frames.ScrollComplete !== undefined) {
    document.title = `FrameMs ${frames.ClickComplete} ${frames.ScrollComplete}`;
  } else {
    notify("ClickComplete", "rgb(230, 55, 148)");
  }
});
addEventListener("scroll", () => notify("ScrollComplete", "rgb(41, 96, 219)"), {once: true});
</script>
HTML
cat > /tmp/run.sh <<'SCRIPT'
#!/bin/sh
set -eu
finish() {
    code=$?
    echo "$code" > "$XDG_RUNTIME_DIR/status"
    if [ "$code" -ne 0 ]; then
        wlrctl toplevel list >&2 || true
    fi
    labwc --exit
}
trap finish EXIT
tick() {
    read -r seconds _ < /proc/uptime
    echo "$1 $seconds"
}
case "$BROWSER" in
    chromium) suffix=' - Chromium'; set -- chromium ;;
    firefox) suffix=' — Mozilla Firefox'; set -- firefox --width 1024 --height 640 ;;
esac
wait_title() {
    timeout 30 wlrctl toplevel waitfor "title:$1$suffix"
}
tick start
"$@" file:///tmp/bench.html >/dev/null &
timeout 90 wlrctl toplevel waitfor "app_id:$BROWSER"
tick mapped
wait_title ReadyForInput
tick ready
wlrctl pointer move -2048 -2048
wlrctl pointer move 640 380
# Firefox can publish a title before the content surface accepts input.
# Confirm pointer delivery before timing the first click.
delta=8
until wlrctl toplevel find "title:PointerReady$suffix" >/dev/null; do
    wlrctl pointer move "$delta" 0
    delta=$((-delta))
    sleep .25
done
tick click
wlrctl pointer click left
tick clickSent
wait_title ClickComplete
tick clicked
wlrctl pointer scroll 10 0
tick scrollSent
wait_title ScrollComplete
tick scrolled
# A click during kinetic scrolling can be consumed by the browser. Request
# the recorded frame times only after both measured intervals are over.
attempt=0
while [ "$attempt" -lt 40 ]; do
    if [ $((attempt % 8)) -eq 0 ]; then
        wlrctl pointer click left
    fi
    line=$(wlrctl toplevel list)
    case "$line" in
        *"FrameMs "*)
            set -- ${line#*FrameMs }
            echo "frames $1 $2"
            exit 0
            ;;
    esac
    attempt=$((attempt+1))
    sleep .1
done
exit 1
SCRIPT
chmod +x /tmp/run.sh
timeout 135 dbus-run-session -- labwc -S /tmp/run.sh
test "$(cat "$XDG_RUNTIME_DIR/status")" = 0
