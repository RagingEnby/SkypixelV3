import logging
from datetime import UTC, datetime, timedelta
from typing import TYPE_CHECKING

import disnake
from curl_cffi.requests.exceptions import RequestException
from dns.exception import DNSException
from mcstatus.responses import JavaStatusResponse

from skypixel import alerts, constants, embed_utils, formatting, subscriptions
from skypixel.clients import http, minecraft
from skypixel.storage.database import Alert, TrackerState
from skypixel.trackers.base import PollingCog

if TYPE_CHECKING:
    from skypixel.app import SkypixelBot


logger: logging.Logger = logging.getLogger(__name__)
MCSTATUS_API_URL: str = "https://api.mcstatus.io/v2/status/java/mc.hypixel.net"


async def _get_motd_from_api() -> list[str] | None:
    data = await http.get_json(MCSTATUS_API_URL)
    if not isinstance(data, dict) or data.get("online") is not True:
        return None
    motd = data.get("motd")
    raw = motd.get("raw") if isinstance(motd, dict) else None
    if not isinstance(raw, str) or not raw:
        return None
    return [line.strip() for line in raw.split("\n")]


async def get_motd() -> list[str]:
    logger.debug("getting mc.hypixel.net motd")
    try:
        status: JavaStatusResponse = await minecraft.get_status("mc.hypixel.net")
    except (OSError, DNSException) as direct_error:
        try:
            fallback_motd: list[str] | None = await _get_motd_from_api()
        except (RequestException, ValueError):  # fmt: skip
            logger.warning("Hypixel MOTD fallback lookup via api.mcstatus.io failed.")
            fallback_motd = None
        if fallback_motd is None:
            raise direct_error from None
        logger.warning(
            "Direct Hypixel MOTD lookup failed; using api.mcstatus.io fallback."
        )
        return fallback_motd
    return [line.strip() for line in status.description.split("\n")]


def send(embed: disnake.Embed, ping: bool = True) -> list[Alert]:
    return alerts.broadcast(subscriptions.current().motd, embed=embed, ping=ping)


class MotdTrackerCog(PollingCog):
    interval: float = 240

    def __init__(self, bot: SkypixelBot) -> None:
        super().__init__(bot)
        self.data: TrackerState[list[str]] = TrackerState(bot.database, "motd")
        self._last_ping: datetime | None = None

    @property
    def last_ping(self) -> timedelta:
        return (
            datetime.now(UTC) - self._last_ping
            if self._last_ping is not None
            else timedelta.max
        )

    def on_motd_update(self, before: list[str], after: list[str]) -> list[Alert]:
        embed = embed_utils.add_footer(
            disnake.Embed(
                title="Hypixel MOTD update!", color=constants.DEFAULT_EMBED_COLOR
            )
        )
        embed.add_field(
            name="Before", value=formatting.ansi_block(before), inline=False
        )
        embed.add_field(name="After", value=formatting.ansi_block(after), inline=False)
        return send(embed, ping=self.should_ping())

    def should_ping(self) -> bool:
        return self.last_ping.total_seconds() / 60 > 10

    async def poll(self) -> None:
        motd = await get_motd()
        if motd != self.data.get("motd"):
            logger.info("MOTD changed from %s to %s.", self.data.get("motd"), motd)
            alerts = []
            if self.data.get("motd"):
                alerts = self.on_motd_update(self.data.get("motd", []), motd)
            pinged = self.should_ping()
            await self.data.replace({**self.data, "motd": motd}, alerts)
            if alerts and pinged:
                self._last_ping = datetime.now(UTC)
