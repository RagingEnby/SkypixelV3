# pyright: reportPrivateUsage=false
import asyncio
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from typing import cast
from unittest.mock import AsyncMock, Mock, patch

import disnake
from disnake.ext import commands

import tests.support as support
from skypixel import app, checks, settings
from skypixel.clients import http, hypixel, mojang


class SettingsTests(unittest.TestCase):
    def test_test_settings_use_temporary_storage_and_fixture_credentials(self) -> None:
        self.assertEqual(support.SETTINGS.storage_dir, Path(support.TEST_STORAGE.name))
        self.assertEqual(support.SETTINGS.bot_token, "test-token")
        self.assertEqual(support.SETTINGS.mongodb_uri, "mongodb://localhost:27017")

    def test_settings_load_from_the_environment(self) -> None:
        with patch.dict(
            os.environ,
            {
                "SKYPIXEL_BOT_TOKEN": "new-token",
                "SKYPIXEL_MONGODB_URI": "new-uri",
                "SKYPIXEL_STORAGE_DIR": "custom",
            },
            clear=True,
        ):
            loaded = settings.Settings.load()
        loaded.validate()
        self.assertEqual(loaded.bot_token, "new-token")
        self.assertEqual(loaded.mongodb_uri, "new-uri")
        self.assertEqual(loaded.storage_dir, Path("custom"))
        self.assertNotIn("new-token", repr(loaded))

    def test_env_file_fills_unset_variables_without_overriding_set_ones(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            env_file = Path(directory) / ".env"
            env_file.write_text(
                "SKYPIXEL_BOT_TOKEN=file-token\nSKYPIXEL_MONGODB_URI=file-uri\n"
            )
            with patch.dict(
                os.environ, {"SKYPIXEL_BOT_TOKEN": "shell-token"}, clear=True
            ):
                settings.load_env_file(env_file)
                loaded = settings.Settings.load()
        self.assertEqual(loaded.bot_token, "shell-token")
        self.assertEqual(loaded.mongodb_uri, "file-uri")

    def test_missing_env_file_is_not_an_error(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            with patch.dict(os.environ, {}, clear=True):
                settings.load_env_file(Path(directory) / ".env")
                self.assertNotIn("SKYPIXEL_BOT_TOKEN", os.environ)

    def test_missing_credentials_get_a_configuration_error(self) -> None:
        with self.assertRaises(settings.ConfigurationError) as error:
            settings.Settings().validate()
        self.assertIn("SKYPIXEL_BOT_TOKEN", str(error.exception))
        self.assertIn("SKYPIXEL_MONGODB_URI", str(error.exception))

    def test_api_url_loads_from_the_environment_and_is_validated(self) -> None:
        with patch.dict(
            os.environ, {"SKYPIXEL_API_URL": "http://api.local:9000/"}, clear=True
        ):
            self.assertEqual(settings.Settings.load().api_url, "http://api.local:9000")
        with self.assertRaises(settings.ConfigurationError):
            settings.Settings(
                bot_token="token", mongodb_uri="uri", api_url="api.local"
            ).validate()


class AppTests(unittest.IsolatedAsyncioTestCase):
    async def test_failed_player_client_close_does_not_skip_http_or_discord(
        self,
    ) -> None:
        bot = app.SkypixelBot(
            support.SETTINGS, command_sync_flags=commands.CommandSyncFlags.none()
        )
        with (
            patch.object(mojang, "close", side_effect=OSError),
            patch.object(http, "close", new_callable=AsyncMock) as close_http,
            self.assertLogs(app.logger, level="ERROR"),
        ):
            await bot.close()
        close_http.assert_awaited_once()
        self.assertTrue(bot.is_closed())

    async def test_the_bot_registers_all_existing_cogs_and_commands(self) -> None:
        with patch.object(http, "close", new_callable=AsyncMock):
            bot = app.create_bot(
                support.SETTINGS, command_sync_flags=commands.CommandSyncFlags.none()
            )
            try:
                self.assertEqual(len(bot.cogs), 12)
                self.assertEqual(
                    {
                        command.body.name
                        for command in bot.application_commands_iterator()
                    },
                    {"itemdb", "ranks", "Execute"},
                )
                self.assertTrue(bot.intents.members)
                self.assertFalse(bot._connection._chunk_guilds)
                for cog in bot.cogs.values():
                    if hasattr(cog, "poll"):
                        self.assertIn(
                            "on_ready", [event for event, _ in cog.get_listeners()]
                        )
            finally:
                await bot.close()

    async def test_notification_retries_keep_one_task_and_stop_on_close(self) -> None:
        bot = app.SkypixelBot(
            support.SETTINGS, command_sync_flags=commands.CommandSyncFlags.none()
        )
        started = asyncio.Event()

        async def run() -> None:
            started.set()
            await asyncio.Future()

        with (
            patch.object(bot.notifications, "run", side_effect=run),
            patch.object(http, "close", new_callable=AsyncMock),
            patch.object(app.subscriptions, "check_channels"),
        ):
            await bot.on_ready()
            await started.wait()
            task = bot._notification_task
            await bot.on_ready()
            self.assertIs(bot._notification_task, task)
            await bot.close()
            assert task is not None
            self.assertTrue(task.cancelled())
            await bot.on_ready()
            self.assertIs(bot._notification_task, task)

    async def test_one_failed_cog_close_does_not_skip_other_resources(self) -> None:
        bot = app.SkypixelBot(
            support.SETTINGS, command_sync_flags=commands.CommandSyncFlags.none()
        )
        good_close = AsyncMock()

        class FailedCog(commands.Cog):
            async def close(self) -> None:
                raise ValueError("close failed")

        class GoodCog(commands.Cog):
            async def close(self) -> None:
                await good_close()

        bot.add_cog(FailedCog())
        bot.add_cog(GoodCog())
        with (
            patch.object(http, "close", new_callable=AsyncMock) as close_http,
            self.assertLogs(app.logger, level="ERROR"),
        ):
            await bot.close()
            await bot.close()
        good_close.assert_awaited_once()
        close_http.assert_awaited_once()
        self.assertTrue(bot.is_closed())

    async def test_startup_loads_items_before_registering_commands(self) -> None:
        events: list[str] = []
        bot = Mock(close=AsyncMock(), start=AsyncMock())

        async def load_items(storage_dir: Path) -> None:
            events.append("items")

        def create_bot(settings: app.Settings, services: app.Services) -> Mock:
            events.append("commands")
            return bot

        with (
            patch.object(
                app.Settings,
                "load",
                return_value=Mock(
                    bot_token="token",
                    mongodb_uri="uri",
                    storage_dir=Path(support.TEST_STORAGE.name),
                ),
            ),
            patch.object(app, "configure_logging"),
            patch.object(app, "error_inbox_client", None),
            patch.object(hypixel, "load_items", side_effect=load_items),
            patch.object(app, "create_bot", side_effect=create_bot),
        ):
            await app.run()
        self.assertEqual(events, ["items", "commands"])
        bot.start.assert_awaited_once_with("token")
        bot.close.assert_awaited_once()

    async def test_startup_failure_closes_the_http_session(self) -> None:
        with (
            patch.object(
                app.Settings,
                "load",
                return_value=Mock(
                    bot_token="token",
                    mongodb_uri="uri",
                    storage_dir=Path(support.TEST_STORAGE.name),
                ),
            ),
            patch.object(app, "configure_logging"),
            patch.object(app, "error_inbox_client", None),
            patch.object(
                hypixel,
                "load_items",
                new_callable=AsyncMock,
                side_effect=ValueError("bad catalog"),
            ),
            patch.object(http, "close", new_callable=AsyncMock) as close,
        ):
            with self.assertRaises(ValueError):
                await app.run()
        close.assert_awaited_once()

    async def test_guild_installed_commands_do_not_need_a_patron_check(self) -> None:
        inter = SimpleNamespace(
            authorizing_integration_owners=SimpleNamespace(user_id=None, guild_id=1)
        )
        bot = Mock()
        self.assertTrue(
            await checks.patron_only_check(
                bot, cast(disnake.Interaction[disnake.Client], inter)
            )
        )
        bot.get_guild.assert_not_called()

    async def test_user_installed_commands_keep_the_patron_role_check(self) -> None:
        member = Mock(get_role=Mock(return_value=None))
        bot = Mock(
            get_guild=Mock(return_value=Mock(get_member=Mock(return_value=member)))
        )
        inter = SimpleNamespace(
            authorizing_integration_owners=SimpleNamespace(user_id=1, guild_id=None),
            author=SimpleNamespace(id=1),
        )
        with self.assertRaises(checks.UserNotAPatron):
            await checks.patron_only_check(
                bot, cast(disnake.Interaction[disnake.Client], inter)
            )
        inter.authorizing_integration_owners.guild_id = 0
        with self.assertRaises(checks.UserNotAPatron):
            await checks.patron_only_check(
                bot, cast(disnake.Interaction[disnake.Client], inter)
            )

    async def test_server_install_authorizes_a_command_installed_both_ways(
        self,
    ) -> None:
        inter = SimpleNamespace(
            authorizing_integration_owners=SimpleNamespace(user_id=1, guild_id=2)
        )
        bot = Mock()
        self.assertTrue(
            await checks.patron_only_check(
                bot, cast(disnake.Interaction[disnake.Client], inter)
            )
        )
        bot.get_guild.assert_not_called()


class ImportTests(unittest.TestCase):
    def test_imports_do_not_open_clients_or_start_the_bot(self) -> None:
        source = """import importlib
import pkgutil
from unittest.mock import patch
with patch("curl_cffi.AsyncSession", side_effect=AssertionError("HTTP session opened")), patch("pymongo.AsyncMongoClient", side_effect=AssertionError("MongoDB client opened")):
    import main
    import skypixel
    for module in pkgutil.walk_packages(skypixel.__path__, "skypixel."):
        importlib.import_module(module.name)
"""
        with tempfile.TemporaryDirectory() as directory:
            environment = {
                **os.environ,
                "PYTHONPATH": str(Path(__file__).resolve().parents[1]),
                "SKYPIXEL_STORAGE_DIR": directory,
            }
            result = subprocess.run(
                [sys.executable, "-c", source],
                cwd=directory,
                env=environment,
                capture_output=True,
                text=True,
                timeout=10,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(list(Path(directory).iterdir()), [])
