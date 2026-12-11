import asyncio
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

from skypixel import app

PROJECT_ROOT: Path = Path(__file__).resolve().parents[1]


def in_use_message(storage_dir: Path) -> str:
    return (
        "Another Skypixel bot is already using the storage folder "
        f"{storage_dir}. Stop it before you start this one."
    )


class StorageLockTests(unittest.TestCase):
    def test_lock_creates_the_folder_and_the_lock_file(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            storage = Path(directory) / "storage" / "nested"
            with app.lock_storage(storage):
                self.assertTrue((storage / app.STORAGE_LOCK_FILE).is_file())

    def test_second_lock_fails_until_the_first_ends(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            storage = Path(directory)
            with app.lock_storage(storage):
                # flock locks belong to the open file, so a second open in this
                # process conflicts the same way another process would.
                with self.assertRaises(app.StorageInUseError) as caught:
                    with app.lock_storage(storage):
                        self.fail("took a lock that was held")
                self.assertEqual(str(caught.exception), in_use_message(storage))
                self.assertNotIn("\n", str(caught.exception))
            with app.lock_storage(storage):
                pass


class StartupLockTests(unittest.TestCase):
    def test_run_stops_before_logging_when_the_folder_is_in_use(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            storage = Path(directory)
            settings = Mock(bot_token="token", mongodb_uri="uri", storage_dir=storage)
            with (
                app.lock_storage(storage),
                patch.object(app.Settings, "load", return_value=settings),
                patch.object(app, "configure_logging") as configure_logging,
                patch.object(app, "Services") as services,
            ):
                with self.assertRaises(app.StorageInUseError):
                    asyncio.run(app.run())
            configure_logging.assert_not_called()
            services.assert_not_called()
            self.assertEqual(
                [path.name for path in storage.iterdir()], [app.STORAGE_LOCK_FILE]
            )

    def test_main_exits_with_the_one_line_message(self) -> None:
        storage = Path("storage")
        with patch.object(app, "run", Mock(side_effect=app.StorageInUseError(storage))):
            with self.assertRaises(SystemExit) as caught:
                app.main()
        self.assertEqual(caught.exception.code, in_use_message(storage))


class SecondProcessTests(unittest.TestCase):
    def test_a_second_bot_process_exits_with_the_message(self) -> None:
        with (
            tempfile.TemporaryDirectory() as workdir,
            tempfile.TemporaryDirectory() as directory,
        ):
            storage = Path(directory)
            environment = {
                "PATH": os.environ.get("PATH", ""),
                "PYTHONPATH": str(PROJECT_ROOT),
                "SKYPIXEL_BOT_TOKEN": "token",
                "SKYPIXEL_MONGODB_URI": "mongodb://127.0.0.1:1",
                "SKYPIXEL_STORAGE_DIR": str(storage),
                "SKYPIXEL_SUBSCRIPTIONS": str(
                    PROJECT_ROOT / "config" / "subscriptions.toml"
                ),
            }
            with app.lock_storage(storage):
                result = subprocess.run(
                    [sys.executable, "-m", "skypixel"],
                    cwd=workdir,
                    env=environment,
                    capture_output=True,
                    text=True,
                    timeout=30,
                    check=False,
                )
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertEqual(result.stderr, in_use_message(storage) + "\n")
            self.assertEqual(result.stdout, "")
            self.assertEqual(
                [path.name for path in storage.iterdir()], [app.STORAGE_LOCK_FILE]
            )


if __name__ == "__main__":
    unittest.main()
