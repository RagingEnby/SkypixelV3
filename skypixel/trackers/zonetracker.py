import logging
from typing import TYPE_CHECKING

from skypixel import alerts, embed_utils, subscriptions
from skypixel.clients import http
from skypixel.storage.database import Alert, TrackerState
from skypixel.trackers.base import PollingCog

if TYPE_CHECKING:
    from skypixel.app import SkypixelBot


URL: str = http.API_URL + "/hypixel/skyblock/zones"
logger: logging.Logger = logging.getLogger(__name__)


async def get_zones() -> set[str]:
    data = await http.get_json(URL)
    zones = data.get("zones") if isinstance(data, dict) else None
    if not isinstance(zones, list) or not all(isinstance(zone, str) for zone in zones):
        raise ValueError("The zone API did not return a zones list.")
    return {zone for zone in zones if isinstance(zone, str)}


class ZoneTrackerCog(PollingCog):
    interval: float = 12000

    def __init__(self, bot: SkypixelBot) -> None:
        super().__init__(bot)
        self.data: TrackerState[list[str]] = TrackerState(bot.database, "zones")
        if not self.data.get("zones"):
            logger.warning("The saved zone list is empty.")

    def on_new_zone(self, zones: set[str]) -> list[Alert]:
        logger.debug("new zones detected: %s", zones)
        embed = embed_utils.make_embed(
            "New SkyBlock Zone Added!",
            "New areas/zones have been added to SkyBlock's API.\n```\n{}\n```".format(
                "\n".join(sorted(zones))
            ),
        )
        return alerts.broadcast(subscriptions.current().zone, [embed])

    async def poll(self) -> None:
        known = self.data.get("zones") or []
        new = await get_zones() - set(known)
        if new:
            alerts = self.on_new_zone(new) if known else []
            await self.data.replace({**self.data, "zones": known + sorted(new)}, alerts)
