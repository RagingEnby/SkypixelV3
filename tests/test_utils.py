import logging
import tempfile
import unittest
from collections.abc import Mapping
from datetime import UTC, datetime
from pathlib import Path
from types import SimpleNamespace
from typing import Any, cast
from unittest.mock import AsyncMock, Mock, patch

import disnake
from disnake.ext import commands

import tests.support as support
from skypixel import alerts, checks, constants, delivery, embed_utils, formatting
from skypixel.commands import owner
from skypixel.commands.guild import GuildCog
from skypixel.commands.logger import DM_NOTICE, LoggerCog
from skypixel.log_setup import RedactingFormatter, configure_logging


class DiscordTests(unittest.IsolatedAsyncioTestCase):
    def test_timestamps_normalize_seconds_and_milliseconds(self) -> None:
        for value, expected in (
            (0, 0),
            (946684800, 946684800),
            (1700000000, 1700000000),
            (1700000000000, 1700000000),
            ("1700000000000", 1700000000),
            ("1700000000000L", 1700000000),
        ):
            with self.subTest(value=value):
                self.assertEqual(formatting.normalize_timestamp(value), expected)

    async def test_response_uses_the_right_interaction_endpoint(self) -> None:
        embed = disnake.Embed(title="Error")
        for done in (False, True):
            placeholder = Mock(flags=Mock(loading=True), delete=AsyncMock())
            inter = SimpleNamespace(
                response=SimpleNamespace(
                    is_done=lambda done=done: done, send_message=AsyncMock()
                ),
                followup=SimpleNamespace(send=AsyncMock()),
                original_response=AsyncMock(return_value=placeholder),
            )
            await delivery.respond(
                cast(disnake.Interaction[disnake.Client], inter), embed=embed
            )
            target = inter.followup.send if done else inter.response.send_message
            target.assert_awaited_once_with(embed=embed, ephemeral=True)
            # A private followup has to remove the public "thinking" message.
            self.assertEqual(placeholder.delete.await_count, int(done))

    async def test_thread_send_failure_is_logged_and_returns_none(self) -> None:
        thread = Mock(spec=disnake.Thread)
        thread.send = AsyncMock(
            side_effect=disnake.Forbidden(
                Mock(status=403, reason="Forbidden"), "No access"
            )
        )
        channel = Mock(spec=disnake.TextChannel, get_thread=Mock(return_value=thread))
        bot = Mock(get_channel=Mock(return_value=channel))
        with self.assertLogs(delivery.logger, level="ERROR"):
            self.assertIsNone(
                await delivery.send_to_channel(bot, 1, "test", thread_id=2)
            )

    async def test_external_guild_forbidden_logs_warning_and_signals_permanent_error(
        self,
    ) -> None:
        channel = Mock(spec=disnake.TextChannel)
        channel.guild = SimpleNamespace(id=999999999999999999)
        channel.send = AsyncMock(
            side_effect=disnake.Forbidden(
                Mock(status=403, reason="Forbidden"),
                {"code": 50013, "message": "Missing Permissions"},
            )
        )
        bot = Mock(get_channel=Mock(return_value=channel))
        with self.assertLogs(delivery.logger, level="WARNING") as captured:
            with self.assertRaises(delivery.PermanentDeliveryError):
                await delivery.send_to_channel(bot, 1, "test", raise_permanent=True)
        self.assertTrue(
            all(record.levelno == logging.WARNING for record in captured.records)
        )

    def test_broadcast_obeys_the_ten_embed_limit(self) -> None:
        embeds = [disnake.Embed(title=str(index)) for index in range(23)]
        built = alerts.broadcast({1: "ping"}, embeds=embeds)
        self.assertEqual([len(alert.embeds) for alert in built], [10, 10, 3])
        # Only the first message pings, so one broadcast pings once.
        self.assertEqual([alert.content for alert in built], ["ping", "", ""])

    async def test_long_embed_fits_discord_limits(self) -> None:
        embed = disnake.Embed(title="t" * 300, description="d" * 5000)
        for _ in range(30):
            embed.add_field(name="n" * 300, value="v" * 2000)
        embed_utils.fit_embed(embed)
        assert embed.title is not None
        assert embed.description is not None
        self.assertLessEqual(len(embed), 6000)
        self.assertLessEqual(len(embed.title), 256)
        self.assertLessEqual(len(embed.description), 4096)
        self.assertLessEqual(len(embed.fields), 25)
        self.assertTrue(
            all(
                field.value is not None and len(field.value) <= 1024
                for field in embed.fields
            )
        )

    def test_cut_code_blocks_stay_closed(self) -> None:
        embed = disnake.Embed(description="```\n" + "d" * 5000 + "```")
        embed.add_field(name="Attributes", value="```\n" + "v" * 2000 + "```")
        embed_utils.fit_embed(embed)
        small = disnake.Embed(description="```\n" + "d" * 5000 + "```")
        embed_utils.fit_embed(small, max_length=3000)
        for text in (embed.description, embed.fields[0].value, small.description):
            assert text is not None
            self.assertTrue(text.endswith("```"))
            self.assertEqual(text.count("```") % 2, 0)
        value = embed.fields[0].value
        assert value is not None
        self.assertLessEqual(len(value), 1024)
        self.assertLessEqual(len(small), 3000)

    def test_truncate_keeps_closed_code_blocks_and_plain_text(self) -> None:
        self.assertEqual(embed_utils.truncate("```a``` bcdef", 9), "```a``` b")
        self.assertEqual(embed_utils.truncate("abcdef", 3), "abc")
        self.assertEqual(embed_utils.truncate("abc", 3), "abc")

    def test_broadcast_splits_large_embeds_without_cutting_text(self) -> None:
        embeds = [disnake.Embed(description="x" * 4000) for _ in range(3)]
        built = alerts.broadcast({1: "ping"}, embeds=embeds)
        self.assertEqual(
            [
                sum(len(disnake.Embed.from_dict(embed)) for embed in alert.embeds)
                for alert in built
            ],
            [4000, 4000, 4000],
        )

    def test_broadcast_without_ping_sends_empty_content_to_every_channel(self) -> None:
        built = alerts.broadcast(
            {1: "a", 2: "b"}, embed=disnake.Embed(title="Alert"), ping=False
        )
        self.assertEqual([alert.channel_id for alert in built], [1, 2])
        self.assertEqual([alert.content for alert in built], ["", ""])
        self.assertEqual(
            [alert.embeds[0].get("title") for alert in built], ["Alert"] * 2
        )

    async def test_combined_embeds_fit_without_changing_cached_embeds(self) -> None:
        embeds = [disnake.Embed(description="x" * 4000) for _ in range(2)]
        embeds[0].add_field(name="Attributes", value="v" * 1000)
        result = embed_utils.fit_embeds(embeds)
        self.assertLessEqual(sum(map(len, result)), 6000)
        self.assertEqual(embeds[0].fields[0].value, "v" * 1000)
        self.assertEqual(embeds[0].description, "x" * 4000)

    async def test_combined_embeds_handle_long_titles_and_footers(self) -> None:
        embeds: list[disnake.Embed] = []
        for _ in range(10):
            embed = disnake.Embed(title="t" * 256)
            embed.set_author(name="a" * 256)
            embed.set_footer(text="f" * 2048)
            embeds.append(embed)
        self.assertLessEqual(sum(map(len, embed_utils.fit_embeds(embeds))), 6000)

    async def test_check_errors_use_a_private_followup(self) -> None:
        cog = LoggerCog(support.make_bot())
        inter = SimpleNamespace(
            response=SimpleNamespace(is_done=lambda: True),
            followup=SimpleNamespace(send=AsyncMock()),
            original_response=AsyncMock(
                return_value=Mock(flags=Mock(loading=False), delete=AsyncMock())
            ),
        )
        await cog.on_slash_command_error(
            cast(disnake.AppCmdInter[disnake.Client], inter),
            checks.UserNotAPatron("Missing role"),
        )
        self.assertEqual(
            inter.followup.send.call_args.kwargs["embed"].title, "Patron Only"
        )
        self.assertTrue(inter.followup.send.call_args.kwargs["ephemeral"])

    async def test_owner_command_checks_the_owner_before_it_runs_code(self) -> None:
        bot = commands.InteractionBot(
            command_sync_flags=commands.CommandSyncFlags.none()
        )
        bot.is_owner = AsyncMock(return_value=False)
        owner.register(bot)
        inter = Mock(send=AsyncMock())
        message = Mock(
            content="```py\nraise RuntimeError('should not run')\n```",
            add_reaction=AsyncMock(),
        )
        command = bot.get_message_command("Execute")
        assert command is not None
        await command.callback(inter, message)
        self.assertEqual(inter.send.call_args.kwargs["embed"].title, "Not Owner")
        message.add_reaction.assert_not_awaited()
        await bot.close()

    async def test_owner_command_retains_its_execution_context(self) -> None:
        bot = commands.InteractionBot(
            command_sync_flags=commands.CommandSyncFlags.none()
        )
        bot.is_owner = AsyncMock(return_value=True)
        owner.register(bot)
        inter = SimpleNamespace(
            author="owner",
            response=SimpleNamespace(defer=AsyncMock()),
            marker=None,
            send=AsyncMock(),
        )
        message = Mock(
            content="```py\ninter.marker = bot.owner_id\n```", add_reaction=AsyncMock()
        )
        bot.owner_id = 42
        command = bot.get_message_command("Execute")
        assert command is not None
        await command.callback(inter, message)
        self.assertEqual(inter.marker, 42)
        # A successful run answers the deferred response.
        inter.send.assert_awaited_once_with("Code ran without errors.")
        await bot.close()

    async def test_owner_command_success_survives_a_failed_reaction(self) -> None:
        bot = commands.InteractionBot(
            command_sync_flags=commands.CommandSyncFlags.none()
        )
        bot.is_owner = AsyncMock(return_value=True)
        owner.register(bot)
        inter = SimpleNamespace(
            author="owner",
            response=SimpleNamespace(defer=AsyncMock()),
            send=AsyncMock(),
        )
        forbidden = disnake.Forbidden(Mock(status=403, reason="Forbidden"), "no")
        message = Mock(
            content="```py\npass\n```", add_reaction=AsyncMock(side_effect=forbidden)
        )
        command = bot.get_message_command("Execute")
        assert command is not None
        with self.assertLogs(owner.logger, level="WARNING"):
            await command.callback(inter, message)
        inter.send.assert_awaited_once_with("Code ran without errors.")
        await bot.close()

    def test_log_formatter_redacts_exception_text(self) -> None:
        try:
            raise ValueError("credential=private-token")
        except ValueError as error:
            record = logging.LogRecord(
                "test",
                logging.ERROR,
                "test.py",
                1,
                "Request failed for %s",
                ("private-token",),
                (type(error), error, error.__traceback__),
            )
        result = RedactingFormatter("%(message)s", ("private-token",)).format(record)
        self.assertNotIn("private-token", result)
        self.assertIn("[redacted]", result)


class LoggingTests(unittest.TestCase):
    def test_only_the_bot_logs_debug_messages(self) -> None:
        root = logging.getLogger()
        level = root.level
        with tempfile.TemporaryDirectory() as directory:
            try:
                configure_logging(Path(directory))
                self.assertFalse(
                    logging.getLogger("pymongo.command").isEnabledFor(logging.DEBUG)
                )
                self.assertTrue(
                    logging.getLogger("skypixel.trackers").isEnabledFor(logging.DEBUG)
                )
            finally:
                for logger in (root, logging.getLogger("disnake")):
                    for handler in list(logger.handlers):
                        if handler.get_name() == "skypixel":
                            logger.removeHandler(handler)
                            handler.close()
                root.setLevel(level)


class DirectMessageLogTests(unittest.IsolatedAsyncioTestCase):
    async def test_attachments_are_linked_and_the_notice_is_sent_once(self) -> None:
        attachment = Mock(url="link", filename="a.png", to_file=AsyncMock())
        second = Mock(url="x" * 600, filename="b.png", to_file=AsyncMock())
        message = Mock(
            content="",
            guild=None,
            attachments=[attachment, second],
            created_at=None,
            channel=Mock(send=AsyncMock()),
            author=Mock(
                bot=False,
                display_name="User",
                id=1,
                color=disnake.Colour(0),
                display_avatar=None,
            ),
        )
        cog = LoggerCog(support.make_bot())
        cog.dm_notices = Mock(__contains__=Mock(return_value=False))
        cog.dm_notices.set_and_save = AsyncMock()
        with patch.object(delivery, "send_to_channel", new_callable=AsyncMock) as send:
            await cog.on_message(message)
        attachment.to_file.assert_not_awaited()
        assert send.await_args is not None
        self.assertNotIn("files", send.await_args.kwargs)
        self.assertEqual(
            [(f.name, f.value) for f in send.await_args.kwargs["embed"].fields],
            [("a.png", "link"), ("b.png", "x" * 600)],
        )
        self.assertEqual(
            send.await_args.kwargs["embed"].color.value, constants.DEFAULT_EMBED_COLOR
        )
        message.channel.send.assert_awaited_once_with(DM_NOTICE)
        cog.dm_notices.set_and_save.assert_awaited_once_with("1", True)
        cog.dm_notices.__contains__.return_value = True
        with patch.object(delivery, "send_to_channel", new_callable=AsyncMock):
            await cog.on_message(message)
        message.channel.send.assert_awaited_once()

    async def test_long_dm_text_is_cut_before_attachment_links(self) -> None:
        attachments: list[Mock] = [
            Mock(url="u" * 230, filename=f"{index}.png") for index in range(10)
        ]
        message = Mock(
            content="t" * 4000,
            guild=None,
            attachments=attachments,
            created_at=None,
            channel=Mock(send=AsyncMock()),
            author=Mock(
                bot=False,
                display_name="User",
                id=1,
                color=disnake.Colour(0),
                display_avatar=None,
            ),
        )
        cog = LoggerCog(support.make_bot())
        cog.dm_notices = Mock(__contains__=Mock(return_value=True))
        with patch.object(delivery, "send_to_channel", new_callable=AsyncMock) as send:
            await cog.on_message(message)
        assert send.await_args is not None
        embed: disnake.Embed = send.await_args.kwargs["embed"]
        self.assertLessEqual(len(embed), 6000)
        self.assertEqual([f.value for f in embed.fields], ["u" * 230] * 10)
        self.assertLess(len(embed.description or ""), 4000)


class OldDateTests(unittest.TestCase):
    def test_text_dates_are_read_as_us_eastern_time(self) -> None:
        # 4:14 PM Eastern standard time is 21:14 UTC.
        self.assertEqual(
            formatting.timestamp_to_unix("11/26/19 4:14 PM"),
            int(datetime(2019, 11, 26, 21, 14, tzinfo=UTC).timestamp()),
        )
        # Daylight time is four hours behind UTC.
        self.assertEqual(
            formatting.timestamp_to_unix("7/1/19 4:14 PM"),
            int(datetime(2019, 7, 1, 20, 14, tzinfo=UTC).timestamp()),
        )


class NumerizeTests(unittest.TestCase):
    def test_values_that_round_up_to_a_thousand_use_the_next_suffix(self) -> None:
        for value, expected in (
            (999, "999"),
            (1000, "1K"),
            (999_994, "999.99K"),
            (999_999, "1M"),
            (999_999_999, "1B"),
            (1_234_567, "1.23M"),
            (7_500_000, "7.5M"),
            (-5000, "-5K"),
        ):
            with self.subTest(value=value):
                self.assertEqual(formatting.numerize(value), expected)


class MemberLogTests(unittest.IsolatedAsyncioTestCase):
    async def test_leave_embed_shows_when_the_member_joined(self) -> None:
        joined_at = datetime(2024, 1, 2, tzinfo=UTC)
        member = Mock(
            spec=disnake.Member,
            joined_at=joined_at,
            display_avatar=None,
            display_name="User",
            mention="<@1>",
        )
        member.name = "user"
        _, kwargs = await self.leave(member)
        self.assertEqual(kwargs["embed"].timestamp, joined_at)

    async def test_uncached_member_leave_is_still_logged(self) -> None:
        user = Mock(
            spec=disnake.User, display_avatar=None, display_name="User", mention="<@1>"
        )
        user.name = "user"
        args, kwargs = await self.leave(user)
        self.assertEqual(args[2], "<@1>")
        self.assertIsNotNone(kwargs["embed"].timestamp)

    async def leave(self, member: Mock) -> tuple[tuple[object, ...], Mapping[str, Any]]:
        """Log a leave of the dev server and return send_to_channel's arguments."""
        guild = Mock(id=constants.DEV_SERVER_ID, icon=None)
        guild.name = "Dev"
        bot = support.make_bot()
        bot.get_guild = Mock(return_value=guild)
        payload = Mock(user=member, guild_id=constants.DEV_SERVER_ID)
        with patch.object(delivery, "send_to_channel", new_callable=AsyncMock) as send:
            await GuildCog(bot).on_raw_member_remove(payload)
        assert send.await_args is not None
        return send.await_args.args, send.await_args.kwargs


class AnsiTests(unittest.TestCase):
    def test_minecraft_codes_become_discord_ansi_escapes(self) -> None:
        self.assertEqual(
            formatting.to_ansi("§aHypixel §c§lSALE§r done"),
            "\u001b[0;38;2;85;255;85mHypixel \u001b[0;38;2;255;85;85m\u001b[1mSALE"
            "\u001b[0m done\u001b[0m",
        )
        self.assertEqual(
            formatting.to_ansi("§o§mold§r"), "\u001b[3m\u001b[9mold\u001b[0m\u001b[0m"
        )
        self.assertEqual(formatting.to_ansi("no codes"), "no codes")
        self.assertEqual(
            formatting.ansi_block(["§6one", "two"]),
            "```ansi\n\u001b[0;38;2;255;170;0mone\u001b[0m\ntwo```",
        )

    def test_obfuscated_text_shows_as_blocks_until_a_color_or_reset(self) -> None:
        self.assertEqual(
            formatting.to_ansi("§kab c§rd§ke§fx"),
            "\u2592\u2592 \u2592\u001b[0md\u2592\u001b[0;38;2;255;255;255mx\u001b[0m",
        )
