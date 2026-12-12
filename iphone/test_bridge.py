import io
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import AsyncMock, patch

import httpx
from pymobiledevice3.remote.core_device.pasteboard_service import (
    POLICY_ALL_PROMISED,
    POLICY_PROMISE_SECONDARY,
    text_item,
)

from iphone import bridge
from iphone.bridge import Bridge


def snapshot(count, *items):
    return {
        "pasteboard": {
            "metadata": {"nonce": "board", "changeCount": count},
            "items": items,
        }
    }


class BridgeTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.board = AsyncMock()
        self.client = AsyncMock()
        self.client.post.return_value = httpx.Response(
            200, request=httpx.Request("POST", "http://localhost")
        )
        self.bridge = Bridge(self.board, self.client, limit=100)

    async def test_phone_copy_and_duplicate_notification(self):
        text = "  hello\n🍏\n"
        info = snapshot(1, {"types": ["public.utf8-plain-text"]})
        self.board.get.side_effect = [info, snapshot(1, text_item(text)), info]
        await self.bridge.check_phone()
        await self.bridge.check_phone()
        self.client.post.assert_awaited_once()
        args = self.client.post.await_args
        self.assertEqual(args.args[0], "/v1/ios/push")
        self.assertEqual(args.kwargs["content"], text.encode())
        self.assertEqual(
            args.kwargs["headers"]["Content-Type"], "text/plain;charset=utf-8"
        )
        self.assertEqual(
            [c.kwargs["data_policy"] for c in self.board.get.await_args_list],
            [POLICY_ALL_PROMISED, POLICY_PROMISE_SECONDARY, POLICY_ALL_PROMISED],
        )

    async def test_linux_copy_and_echoes_in_both_directions(self):
        async def lines():
            yield ": keepalive"
            yield 'data: {"origin":"iPhone (CoreDevice)","text":"mine"}'
            yield 'data: {"origin":"linux","text":"one\\ntwo"}'

        self.board.set_text.return_value = snapshot(2)
        with self.assertRaises(ConnectionError):
            await self.bridge.from_linux(lines())
        self.board.set_text.assert_awaited_once_with("one\ntwo")
        self.board.get.return_value = snapshot(2, text_item("one\ntwo"))
        await self.bridge.check_phone()
        self.client.post.assert_not_awaited()
        self.board.get.assert_awaited_once()

    async def test_skip_empty_image_and_oversized_text(self):
        large = snapshot(3, text_item("🍏" * 26))
        self.board.get.side_effect = [
            snapshot(1),
            snapshot(2, {"types": ["public.jpeg"]}),
            large,
            large,
        ]
        for _ in range(3):
            await self.bridge.check_phone()
        self.client.post.assert_not_awaited()
        self.assertEqual(self.board.get.await_count, 4)


class PairTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        tmp = self.enterContext(TemporaryDirectory())
        self.device = Path(tmp) / "iphone.udid"
        self.enterContext(patch.object(bridge, "CONFIG", Path(tmp)))
        self.enterContext(patch.object(bridge, "DEVICE", self.device))
        self.devices = self.enterContext(patch.object(bridge.usbmux, "list_devices"))
        self.usb = SimpleNamespace(serial="one", connection_type="USB")
        self.devices.return_value = [
            SimpleNamespace(serial="two", connection_type="Network"),
            self.usb,
        ]
        self.connect = self.enterContext(patch.object(bridge, "create_using_usbmux"))
        self.phone = self.connect.return_value.__aenter__.return_value
        self.phone.paired = True
        self.phone.udid = "one"
        self.phone.product_type = "iPhone"
        self.phone.get_developer_mode_status.return_value = True

    async def test_pair_usb_only(self):
        await bridge.pair(False)
        self.connect.assert_awaited_once_with(
            serial="one", connection_type="USB", pair_timeout=120
        )
        self.phone.set_enable_wifi_connections.assert_not_awaited()
        self.assertEqual(self.device.read_text(), "one\n")

    async def test_reveal_and_resume_with_same_phone(self):
        self.phone.get_developer_mode_status.side_effect = [False, True]
        with (
            patch.object(
                bridge.AmfiService, "reveal_developer_mode_option_in_ui"
            ) as reveal,
            patch("sys.stdin.isatty", return_value=True),
            patch("builtins.input"),
        ):
            await bridge.pair(True)
        reveal.assert_awaited_once()
        self.assertEqual(self.connect.await_count, 2)
        self.assertEqual(self.connect.await_args.kwargs["serial"], "one")
        self.phone.set_enable_wifi_connections.assert_awaited_once_with(True)
        self.assertEqual(self.device.read_text(), "one\n")

    async def test_waits_for_usb_even_if_wifi_is_visible(self):
        network = SimpleNamespace(serial="two", connection_type="Network")
        self.devices.side_effect = [
            FileNotFoundError(),
            [],
            [network],
            [network, self.usb],
        ]
        with (
            patch("sys.stderr", new_callable=io.StringIO) as output,
            patch.object(bridge.asyncio, "sleep") as sleep,
            self.assertLogs(bridge.LOG, level="INFO") as logs,
        ):
            await bridge.pair(True)
        self.assertEqual(output.getvalue(), "")
        self.assertEqual(sum("Waiting" in line for line in logs.output), 1)
        self.assertEqual(sleep.await_count, 3)
        self.connect.assert_awaited_once_with(
            serial="one", connection_type="USB", pair_timeout=120
        )
        self.phone.set_enable_wifi_connections.assert_awaited_once_with(True)

    async def test_spinner_clears_on_usb_connection_and_cancel(self):
        with (
            patch("sys.stderr", new_callable=io.StringIO) as output,
            patch.object(output, "isatty", return_value=True),
            patch.dict(bridge.os.environ, TERM="xterm", NO_COLOR="1", COLUMNS="80"),
            patch.object(bridge.asyncio, "sleep") as sleep,
        ):
            self.devices.side_effect = [[], [self.usb], []]
            self.assertEqual(await bridge.wait_for_usb(), "one")
            line = output.getvalue()
            self.assertIn("⠋ Waiting", line)
            self.assertIn("⠙ Waiting", line)
            self.assertTrue(line.endswith("\r\033[K"))
            self.assertEqual(self.devices.await_count, 2)

            output.seek(0)
            output.truncate()
            sleep.side_effect = bridge.asyncio.CancelledError
            with self.assertRaises(bridge.asyncio.CancelledError):
                await bridge.wait_for_usb()
            self.assertTrue(output.getvalue().endswith("\r\033[K"))

    async def test_usb_wait_timeout_explains_what_to_check(self):
        self.devices.return_value = []
        with (
            patch.object(bridge.asyncio, "sleep", side_effect=TimeoutError),
            self.assertRaisesRegex(SystemExit, "USB data cable and usbmuxd"),
        ):
            await bridge.pair(True)
        self.connect.assert_not_awaited()
        self.assertFalse(self.device.exists())

    async def test_cancel_while_waiting_preserves_saved_pairing(self):
        self.device.write_text("saved\n")
        self.devices.return_value = []
        with (
            patch.object(
                bridge.asyncio, "sleep", side_effect=bridge.asyncio.CancelledError
            ),
            self.assertRaises(bridge.asyncio.CancelledError),
        ):
            await bridge.pair(True)
        self.connect.assert_not_awaited()
        self.assertEqual(self.device.read_text(), "saved\n")

    async def test_ambiguous_device_does_not_replace_pairing(self):
        self.device.write_text("saved\n")
        self.devices.return_value = [self.usb, self.usb]
        with self.assertRaisesRegex(SystemExit, "one unlocked iPhone"):
            await bridge.pair(True)
        self.connect.assert_not_awaited()
        self.assertEqual(self.device.read_text(), "saved\n")
