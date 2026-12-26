"""Format numbers, timestamps, and Minecraft text for Discord."""

import datetime
import re
from zoneinfo import ZoneInfo

from skypixel import constants

COLOR_CODE_PATTERN: re.Pattern[str] = re.compile(r"§[0-9a-fA-Fklmnor]")
# Minecraft format codes and their ansi escapes: bold, strikethrough, underline,
# italic, and reset. Obfuscated text (k) has no escape and becomes OBFUSCATED.
ANSI_FORMATS: dict[str, int] = {"l": 1, "m": 9, "n": 4, "o": 3, "r": 0}
OBFUSCATED: str = "\u2592"
# Old items carry their creation time as text in Hypixel's server time, which
# is US Eastern.
HYPIXEL_TIMEZONE: ZoneInfo = ZoneInfo("America/New_York")


def remove_color_codes(string: str) -> str:
    return COLOR_CODE_PATTERN.sub("", string)


def clean_rankname(rankname: str) -> str:
    """Remove the color codes from a rank API name, which writes them with &."""
    return re.sub(r"[§&][0-9a-fA-Fklmnor]", "", rankname)


def to_ansi(string: str) -> str:
    """Turn Minecraft color codes into the escapes of a Discord ansi code block.

    Colors use 24-bit escapes with Minecraft's exact RGB values. Obfuscated
    text shows as a block character in place of each letter.
    """
    if not COLOR_CODE_PATTERN.search(string):
        return string
    parts: list[str] = []
    obfuscated = False
    position = 0
    for match in COLOR_CODE_PATTERN.finditer(string):
        parts.append(_obfuscate(string[position : match.start()], obfuscated))
        position = match.end()
        code = match.group()[1].lower()
        if code in constants.COLOR_CODES:
            # A Minecraft color code also clears every format.
            obfuscated = False
            red, green, blue = constants.COLOR_CODES[code].to_bytes(3)
            parts.append(f"\u001b[0;38;2;{red};{green};{blue}m")
        elif code == "k":
            obfuscated = True
        else:
            obfuscated = obfuscated and code != "r"
            parts.append(f"\u001b[{ANSI_FORMATS[code]}m")
    parts.append(_obfuscate(string[position:], obfuscated))
    return "".join(parts) + "\u001b[0m"


def _obfuscate(text: str, obfuscated: bool) -> str:
    if not obfuscated:
        return text
    return "".join(char if char.isspace() else OBFUSCATED for char in text)


def ansi_block(lines: list[str]) -> str:
    """Return a code block that shows the lines with their Minecraft colors."""
    return "```ansi\n" + "\n".join(to_ansi(line) for line in lines) + "```"


def numerize(num: int | float) -> str:
    if abs(num) < 1000:
        return str(num)
    num = round(num)
    suffixes = ("", "K", "M", "B", "T")
    magnitude = 0
    # Round first, so 999,999 becomes 1M and not 1000K.
    while abs(round(num, 2)) >= 1000 and magnitude < len(suffixes) - 1:
        num /= 1000
        magnitude += 1
    return f"{num:.2f}".rstrip("0").rstrip(".") + suffixes[magnitude]


def timestamp_to_unix(date_str: str) -> int:
    try:
        return int(date_str)
    except ValueError:
        pass
    for date_format in ("%m/%d/%y %I:%M %p", "%d/%m/%y %H:%M"):
        try:
            parsed = datetime.datetime.strptime(date_str, date_format)
            return int(parsed.replace(tzinfo=HYPIXEL_TIMEZONE).timestamp())
        except ValueError:
            continue
    raise ValueError(f"Invalid timestamp: {date_str}")


def normalize_timestamp(timestamp: str | int) -> int:
    if isinstance(timestamp, str):
        timestamp = timestamp_to_unix(timestamp)
    return timestamp if abs(timestamp) < 100_000_000_000 else timestamp // 1000
