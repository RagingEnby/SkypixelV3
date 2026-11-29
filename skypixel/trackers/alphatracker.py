import logging
from typing import TYPE_CHECKING

import disnake
from mcstatus.responses import JavaStatusResponse

from skypixel import alerts, constants, embed_utils, formatting, subscriptions
from skypixel.clients import minecraft
from skypixel.storage.database import Alert, TrackerState
from skypixel.trackers.base import PollingCog

if TYPE_CHECKING:
    from mcstatus.responses._raw import RawJavaResponse, RawJavaResponseMotd

    from skypixel.app import SkypixelBot


logger: logging.Logger = logging.getLogger(__name__)

# One value of the flattened status: a name, a number, or the raw MOTD.
type AlphaValue = str | int | RawJavaResponseMotd


def flatten_status(status: RawJavaResponse) -> dict[str, AlphaValue]:
    return {
        "MC Version": status["version"]["name"],
        "Version Protocol": status["version"]["protocol"],
        "Max Players": status["players"]["max"],
        "MOTD": status["description"],
    }


async def get_alpha_data() -> dict[str, AlphaValue]:
    status: JavaStatusResponse = await minecraft.get_status("alpha.hypixel.net")
    return flatten_status(status.raw)


def send(embed: disnake.Embed) -> list[Alert]:
    return alerts.broadcast(subscriptions.current().alpha, embed=embed)


class AlphaTrackerCog(PollingCog):
    interval: float = 240

    def __init__(self, bot: SkypixelBot) -> None:
        super().__init__(bot)
        self.data: TrackerState[AlphaValue] = TrackerState(bot.database, "alpha")

    def on_status_update(
        self, before: dict[str, AlphaValue], after: dict[str, AlphaValue]
    ) -> list[Alert]:
        diff = [k for k, v in after.items() if v != before.get(k)]
        if not diff:
            return []
        embed = embed_utils.add_footer(
            disnake.Embed(
                title="Alpha Status Updated!", color=constants.DEFAULT_EMBED_COLOR
            )
        )
        for key in diff:
            old, new = before.get(key), after[key]
            if isinstance(old, str) and isinstance(new, str) and "§" in old + new:
                value = (
                    f"Before:\n{formatting.ansi_block(old.split('\n'))}\n"
                    f"After:\n{formatting.ansi_block(new.split('\n'))}"
                )
            else:
                value = f"Before: `{old}`\nAfter: `{new}`"
            embed.add_field(name=key, value=value, inline=False)
        return send(embed)

    async def poll(self) -> None:
        status = await get_alpha_data()
        if status != self.data.to_dict():
            alerts: list[Alert] = []
            if self.data.to_dict():
                logger.info("%s != %s", status, self.data.to_dict())
                alerts = self.on_status_update(self.data.to_dict(), status)
            await self.data.replace(status, alerts)
