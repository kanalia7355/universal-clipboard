import unittest
from unittest.mock import AsyncMock

import httpx
from pymobiledevice3.remote.core_device.pasteboard_service import (
    POLICY_ALL_PROMISED,
    POLICY_PROMISE_SECONDARY,
    text_item,
)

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
