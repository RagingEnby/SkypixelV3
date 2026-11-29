"""Build the tracker alerts that the outbox sends."""

import disnake

from skypixel.embed_utils import fit_embed, fit_embeds
from skypixel.storage.database import Alert


def broadcast(
    channels: dict[int, str],
    *,
    embed: disnake.Embed | None = None,
    embeds: list[disnake.Embed] | None = None,
    ping: bool = True,
) -> list[Alert]:
    """Return the alerts that send the embeds to each channel with its ping.

    A long embed list is split into messages of at most 10 embeds and 6000
    characters.
    """
    batches: list[list[disnake.Embed]] = []
    if embeds is None:
        batches.append([embed] if embed is not None else [])
    else:
        batch: list[disnake.Embed] = []
        length = 0
        for candidate in embeds:
            fit_embed(candidate)
            if batch and (len(batch) == 10 or length + len(candidate) > 6000):
                batches.append(batch)
                batch, length = [], 0
            batch.append(candidate)
            length += len(candidate)
        if batch:
            batches.append(batch)
    # Ping only with the first message, so a split broadcast pings once.
    return [
        make_alert(channel_id, content if ping and index == 0 else "", embeds=batch)
        for index, batch in enumerate(batches)
        for channel_id, content in channels.items()
    ]


def make_alert(
    channel_id: int,
    content: str | None = None,
    *,
    thread_id: int | None = None,
    embed: disnake.Embed | None = None,
    embeds: list[disnake.Embed] | None = None,
) -> Alert:
    """Return an alert for a tracker to save with its state."""
    messages = embeds if embeds is not None else [embed] if embed is not None else []
    return Alert(
        channel_id,
        content,
        tuple(message.to_dict() for message in fit_embeds(messages)),
        thread_id,
    )
