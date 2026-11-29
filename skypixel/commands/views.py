import logging
from contextlib import suppress

import disnake

from skypixel import embed_utils

logger: logging.Logger = logging.getLogger(__name__)


async def report_callback_error(
    error: Exception, interaction: disnake.Interaction[disnake.Client]
) -> None:
    """Log an error from a view or modal callback and tell the user.

    disnake's default prints these errors to stderr, where the log file and
    the error inbox do not see them. The reply reuses the slash command
    error text.
    """
    logger.error("A view or modal callback failed.", exc_info=error)
    with suppress(disnake.HTTPException):
        await interaction.send(
            embed=embed_utils.make_error(
                "Unknown Error",
                "An error occurred while processing your command. Please contact @ragingenby for support.",
            ),
            ephemeral=True,
        )


class OwnedView(disnake.ui.View):
    def __init__(
        self, inter: disnake.Interaction[disnake.Client], *, timeout: float = 180
    ) -> None:
        super().__init__(timeout=timeout)
        self.inter: disnake.Interaction[disnake.Client] = inter
        # The latest interaction that edited the view's message. Its token is
        # newer than the command's, which expires after 15 minutes.
        self.message_inter: disnake.Interaction[disnake.Client] = inter

    async def interaction_check(
        self, interaction: disnake.MessageInteraction[disnake.Client]
    ) -> bool:
        if interaction.user == self.inter.user:
            return True
        await interaction.response.send_message(
            embed=embed_utils.make_error(
                "Not your interaction!",
                "You cannot interact with another user's buttons.",
            ),
            ephemeral=True,
        )
        return False

    async def on_error(
        self,
        error: Exception,
        item: disnake.ui.Item[disnake.ui.View],
        interaction: disnake.MessageInteraction[disnake.Client],
    ) -> None:
        await report_callback_error(error, interaction)

    async def on_timeout(self) -> None:
        for item in self.children:
            if isinstance(item, disnake.ui.Button):
                item.disabled = True
        with suppress(disnake.HTTPException):
            await self.message_inter.edit_original_message(view=self)
