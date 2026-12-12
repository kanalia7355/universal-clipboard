"""Sync a trusted iPhone's general pasteboard with the local UClip daemon."""

import argparse
import asyncio
import json
import logging
import os
import shutil
import sys
from pathlib import Path

import httpx
from pymobiledevice3 import usbmux
from pymobiledevice3.exceptions import (
    AlreadyMountedError,
    ConnectionFailedToUsbmuxdError,
    DeviceNotFoundError,
    InvalidServiceError,
    NoDeviceConnectedError,
    PyMobileDevice3Exception,
)
from pymobiledevice3.lockdown import create_using_mobdev2, create_using_usbmux
from pymobiledevice3.remote.core_device.pasteboard_service import (
    PASTEBOARD_CHANGED_NOTIFICATION,
    POLICY_ALL_PROMISED,
    POLICY_PROMISE_SECONDARY,
    PasteboardService,
    snapshot_text,
)
from pymobiledevice3.remote.tunnel_service import CoreDeviceTunnelProxy
from pymobiledevice3.remote.userspace_tunnel import TunnelProvider, UserspaceRsdTunnel
from pymobiledevice3.services.amfi import AmfiService
from pymobiledevice3.services.mobile_image_mounter import auto_mount
from pymobiledevice3.services.notification_proxy import NotificationProxyService

CONFIG = Path(os.getenv("XDG_CONFIG_HOME", Path.home() / ".config")) / "uclip"
DEVICE = CONFIG / "iphone.udid"
ORIGIN = "iPhone (CoreDevice)"
LOG = logging.getLogger("uclip-iphone")


async def usb_serial():
    # On Linux, plugging in the first phone can start usbmuxd itself.
    try:
        devices = [d for d in await usbmux.list_devices() if d.connection_type == "USB"]
    except (OSError, ConnectionFailedToUsbmuxdError):
        return None
    if len(devices) > 1:
        raise SystemExit("Leave only one unlocked iPhone connected by USB and retry.")
    return devices[0].serial if devices else None


async def wait_for_usb():
    serial = await usb_serial()
    if serial:
        return serial

    message = "Waiting for an unlocked iPhone over USB (2 min, Ctrl+C to cancel)"
    animate = sys.stderr.isatty() and os.getenv("TERM") != "dumb"
    if not animate:
        LOG.info(message)
    try:
        while not serial:
            if animate:
                # Animate in place while keeping USB discovery at one poll per second.
                width = shutil.get_terminal_size().columns
                label = message[: max(0, width - 3)]
                for frame in "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏":
                    if not os.getenv("NO_COLOR"):
                        frame = f"\033[36m{frame}\033[0m"
                    print(f"\r{frame} {label}", end="", file=sys.stderr, flush=True)
                    await asyncio.sleep(0.1)
            else:
                await asyncio.sleep(1)
            serial = await usb_serial()
        return serial
    finally:
        if animate:
            print("\r\033[K", end="", file=sys.stderr, flush=True)


async def pair(wifi):
    try:
        async with asyncio.timeout(120):
            serial = await wait_for_usb()
    except TimeoutError:
        raise SystemExit(
            "No iPhone detected. Check the USB data cable and usbmuxd, then rerun setup."
        ) from None
    LOG.info("Tap Trust on the iPhone if prompted.")
    if await pair_usb(serial, wifi):
        return
    LOG.info(
        "On iPhone, enable Settings > Privacy & Security > Developer Mode. "
        "Restart, unlock and confirm the prompt."
    )
    if sys.stdin.isatty():
        input("Press Enter when the same iPhone is unlocked and reconnected by USB. ")
        if await pair_usb(serial, wifi):
            return
    raise SystemExit("Developer Mode is required. Enable it and rerun setup.")


async def pair_usb(serial, wifi):
    async with await create_using_usbmux(
        serial=serial, connection_type="USB", pair_timeout=120
    ) as phone:
        if (
            not phone.paired
            or not phone.udid
            or not phone.product_type.startswith("iPhone")
        ):
            raise SystemExit("Expected a trusted iPhone.")
        if not await phone.get_developer_mode_status():
            try:
                await AmfiService(phone).reveal_developer_mode_option_in_ui()
            except (PyMobileDevice3Exception, OSError):
                LOG.warning("Could not reveal the Developer Mode switch automatically.")
            return False
        if wifi:
            await phone.set_enable_wifi_connections(True)
        CONFIG.mkdir(parents=True, exist_ok=True)
        DEVICE.write_text(phone.udid + "\n")
        LOG.info("Paired iPhone on iOS %s.", phone.product_version)
        return True


async def provider(udid, wifi):
    try:
        phone = await create_using_usbmux(
            serial=udid, autopair=False, connection_type="USB"
        )
        link = "USB"
    except (
        OSError,
        NoDeviceConnectedError,
        DeviceNotFoundError,
        ConnectionFailedToUsbmuxdError,
    ):
        if not wifi:
            raise
        phone = await create_using_mobdev2(udid=udid, timeout=4)
        link = "Wi-Fi"
    try:
        if not phone.paired or phone.udid != udid:
            raise RuntimeError("Device does not match the paired iPhone")
        proxy = await CoreDeviceTunnelProxy.create(phone)
        LOG.info("Connected via %s to iOS %s.", link, phone.product_version)
        return TunnelProvider(proxy, phone)
    except BaseException:
        await phone.close()
        raise


def revision(reply):
    meta = reply["pasteboard"]["metadata"]
    return meta["nonce"], meta["changeCount"]


class Bridge:
    def __init__(self, board, client, limit):
        self.board = board
        self.client = client
        self.limit = limit
        self.lock = asyncio.Lock()
        self.seen = None

    async def check_phone(self):
        # Serialize PULL and SET on the same connection. Even if the SET
        # notification arrives before the reply, its changeCount is ours.
        async with self.lock, asyncio.timeout(8):
            info = await self.board.get(data_policy=POLICY_ALL_PROMISED)
            if revision(info) == self.seen:
                return
            self.seen = revision(info)
            items = info["pasteboard"].get("items") or []
            if not any(
                t in ("public.utf8-plain-text", "public.plain-text", "public.text")
                for item in items
                for t in item.get("types", [])
            ):
                return
            # Resolving all rich representations can stall Notes for a minute.
            data = await self.board.get(data_policy=POLICY_PROMISE_SECONDARY)
            self.seen = revision(data)
            text = snapshot_text(data)
        if text and len(text.encode()) <= self.limit:
            response = await self.client.post(
                "/v1/ios/push",
                content=text.encode(),
                headers={"Content-Type": "text/plain;charset=utf-8"},
            )
            response.raise_for_status()

    async def from_linux(self, lines):
        async for line in lines:
            if not line.startswith("data: "):
                continue
            item = json.loads(line[6:])
            text = item.get("text")
            if item["origin"] == ORIGIN or not text or len(text.encode()) > self.limit:
                continue
            async with self.lock, asyncio.timeout(8):
                reply = await self.board.set_text(text)
                self.seen = revision(reply)
        raise ConnectionError("UClip stream closed")

    async def run(self, notifications):
        await notifications.notify_register_dispatch(PASTEBOARD_CHANGED_NOTIFICATION)
        async with asyncio.timeout(8):
            self.seen = revision(await self.board.get(data_policy=POLICY_ALL_PROMISED))
        async with self.client.stream("GET", "/v1/ios/stream") as response:
            response.raise_for_status()
            lines = response.aiter_lines()
            if await anext(lines) != ": connected":
                raise SystemExit(
                    "Update the Linux UClip daemon for live-only streaming."
                )
            LOG.info("Ready for native text copy and paste.")
            async with asyncio.TaskGroup() as tasks:
                tasks.create_task(self.from_linux(lines))
                tasks.create_task(self.watch_phone(notifications))
                # Detect a silently broken Wi-Fi connection even while idle.
                while True:
                    await asyncio.sleep(20)
                    await self.check_phone()

    async def watch_phone(self, notifications):
        async for note in notifications.receive_notification():
            if note.get("Name") == PASTEBOARD_CHANGED_NOTIFICATION:
                await self.check_phone()
        raise ConnectionError("iPhone notifications stopped")


async def run(wifi):
    udid = DEVICE.read_text().strip()
    if not udid:
        raise SystemExit("Pair an iPhone first.")
    cfg = json.loads((CONFIG / "config.json").read_text())
    url = f"http://127.0.0.1:{cfg.get('port', 8377)}"
    limit = cfg.get("max_payload_mb", 5) << 20
    tunnel = UserspaceRsdTunnel(provider_factory=lambda: provider(udid, wifi))
    # A phone that is asleep or away is normal. Keep the process around
    # instead of reloading the Python environment for every discovery attempt.
    waiting = False
    while True:
        try:
            async with asyncio.timeout(20):
                rsd = await tunnel.aopen()
            break
        except (
            DeviceNotFoundError,
            NoDeviceConnectedError,
            ConnectionFailedToUsbmuxdError,
            OSError,
        ):
            if not waiting:
                LOG.info("Waiting for the paired iPhone.")
                waiting = True
            await asyncio.sleep(3)
    try:
        try:
            rsd.get_service_port(PasteboardService.SERVICE_NAME)
        except InvalidServiceError:
            LOG.info("Checking for a missing Developer Disk Image.")
            try:
                await auto_mount(rsd)
            except AlreadyMountedError:
                raise SystemExit(
                    "Mounted image lacks the pasteboard service. Update the Developer Disk Image."
                )
            # Reconnect for an updated service list.
            return
        async with (
            PasteboardService(rsd) as board,
            NotificationProxyService(rsd) as notifications,
            httpx.AsyncClient(base_url=url, trust_env=False, timeout=45) as client,
        ):
            await Bridge(board, client, limit).run(notifications)
    finally:
        await tunnel.aclose()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--pair", action="store_true", help="trust and remember the single USB iPhone"
    )
    parser.add_argument(
        "--wifi",
        action="store_true",
        help="enable or use Wi-Fi pairing in addition to USB",
    )
    args = parser.parse_args()
    logging.basicConfig(level=logging.WARNING, format="%(message)s")
    LOG.setLevel(logging.INFO)
    os.umask(0o077)
    try:
        asyncio.run(pair(args.wifi) if args.pair else run(args.wifi))
    except KeyboardInterrupt:
        raise SystemExit(130) from None
    except (PyMobileDevice3Exception, OSError, httpx.HTTPError, ExceptionGroup) as exc:
        # Never include clipboard payloads or device identifiers in the journal.
        while isinstance(exc, BaseExceptionGroup):
            exc = exc.exceptions[0]
        raise SystemExit(f"iPhone sync unavailable ({type(exc).__name__}).") from None
