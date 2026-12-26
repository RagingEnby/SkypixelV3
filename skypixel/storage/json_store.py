import asyncio
import json
import os
import stat
import tempfile
from collections.abc import Mapping
from contextlib import suppress
from pathlib import Path

from skypixel.domain.types import JSON


class StorageError(ValueError):
    pass


def read_json(file_path: str | Path) -> dict[str, JSON]:
    path = Path(file_path)
    try:
        with path.open(encoding="utf-8") as file:
            data: JSON = json.load(file)
    except (json.JSONDecodeError, UnicodeDecodeError) as error:
        raise StorageError(
            f"Cannot read JSON from {path}. Repair the file before starting the bot."
        ) from error
    if not isinstance(data, dict):
        raise StorageError(f"Expected a JSON object in {path}.")
    return data


def _write_atomic(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary: Path | None = None
    try:
        with tempfile.NamedTemporaryFile(
            mode="w",
            encoding="utf-8",
            dir=path.parent,
            prefix=f".{path.name}.",
            delete=False,
        ) as file:
            temporary = Path(file.name)
            file.write(content)
            file.flush()
            os.fsync(file.fileno())
        # Temporary files are created with mode 0600. Keep the old file's mode.
        with suppress(FileNotFoundError):
            os.chmod(temporary, stat.S_IMODE(path.stat().st_mode))
        os.replace(temporary, path)
    finally:
        if temporary is not None:
            temporary.unlink(missing_ok=True)


async def write_json(file_path: str | Path, data: Mapping[str, object]) -> None:
    content = json.dumps(data, indent=2)
    await asyncio.to_thread(_write_atomic, Path(file_path), content)
