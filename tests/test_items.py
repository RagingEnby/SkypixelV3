import asyncio
import re
import unittest
from unittest.mock import AsyncMock, Mock, patch

import disnake
from pymongo.errors import PyMongoError

import tests.support as support
from skypixel.clients import hypixel
from skypixel.commands.item_views import SoulSearchView, make_item_embed
from skypixel.commands.itemdb import ItemDBCog, autocomplete_memento
from skypixel.commands.rank_views import RankListView
from skypixel.commands.views import OwnedView
from skypixel.domain.items import (
    fix_item,
    make_playername_regex,
    make_rank_regex,
    player_filter,
)
from skypixel.domain.types import Document, PrefixRank
from skypixel.storage.items import soul_rank_pipeline


def field_value(embed: disnake.Embed, index: int) -> str:
    """Return the text of one embed field, which must be set."""
    value = embed.fields[index].value
    assert value is not None
    return value


class ItemTests(unittest.IsolatedAsyncioTestCase):
    async def test_single_soul_removed_during_search_keeps_the_summary(self) -> None:
        cog = ItemDBCog(support.make_bot())
        inter = Mock(send=AsyncMock())
        with (
            patch.object(cog.item_db, "search_souls", return_value={"NON": 1}),
            patch.object(cog.item_db, "find_one", return_value=None),
        ):
            await cog.soul_search_cmd.callback(cog, inter)
        self.assertEqual(len(inter.send.call_args.kwargs["embeds"]), 1)

    async def test_a_name_that_mementos_share_searches_all_of_them(self) -> None:
        self.addCleanup(hypixel.initialize, support.ITEMS)
        hypixel.initialize(
            [
                *support.ITEMS,
                {"id": "SLICE_RED", "name": "Cake Slice", "category": "MEMENTO"},
                {"id": "SLICE_BLUE", "name": "Cake Slice", "category": "MEMENTO"},
            ]
        )
        cog = ItemDBCog(support.make_bot())
        inter = support.make_inter()
        for typed, expected in (
            ("cake", ["SLICE_RED", "SLICE_BLUE"]),
            ("slice_red", ["SLICE_RED"]),
            ("test", ["TEST_MEMENTO"]),
        ):
            choices = await autocomplete_memento(inter, typed)
            self.assertEqual(len(choices), 1)
            with (
                self.subTest(typed=typed),
                patch.object(cog.item_db, "find_one", return_value=None) as find,
            ):
                for picked in choices.values():
                    await cog.memento_search_cmd.callback(cog, inter, picked, 1)
                find.assert_awaited_once_with(
                    {"itemId": {"$in": expected}, "extraAttributes.edition": 1}
                )

    async def test_lore_reply_is_deferred_and_fits_discord_limits(self) -> None:
        cog = ItemDBCog(support.make_bot())
        inter = support.make_inter(component=Mock(custom_id="view_lore|item"))
        with patch.object(
            cog.item_db,
            "find_one",
            return_value={"itemId": "ITEM", "lore": ["x" * 5000]},
        ):
            await cog.on_button_click(inter)
        inter.response.defer.assert_awaited_once_with(ephemeral=True, with_message=True)
        self.assertLessEqual(
            len(inter.send.call_args.kwargs["embed"].description), 4096
        )
        self.assertTrue(inter.send.call_args.kwargs["ephemeral"])

    async def test_a_failed_lore_lookup_is_logged_and_answered(self) -> None:
        cog = ItemDBCog(support.make_bot())
        inter = support.make_inter(component=Mock(custom_id="view_lore|item"))
        with (
            patch.object(cog.item_db, "find_one", side_effect=PyMongoError),
            self.assertLogs("skypixel.commands.views", level="ERROR"),
        ):
            await cog.on_button_click(inter)
        self.assertEqual(inter.send.call_args.kwargs["embed"].title, "Unknown Error")
        self.assertTrue(inter.send.call_args.kwargs["ephemeral"])

    async def test_old_fields_are_repaired_without_changing_the_cached_item(
        self,
    ) -> None:
        raw: Document = {
            "previousOwners": {},
            "lastChecked": {},
            "start": {},
            "createdAt": 1700000000,
        }
        fixed = fix_item(raw)
        self.assertEqual(
            fixed,
            {
                "previousOwners": [],
                "lastChecked": 0,
                "start": 0,
                "created_at": 1700000000000,
            },
        )
        self.assertIsInstance(raw["previousOwners"], dict)
        self.assertEqual(raw["createdAt"], 1700000000)

    async def test_rank_and_name_filters_apply_together(self) -> None:
        cases: tuple[tuple[PrefixRank | None, str, bool], ...] = (
            ("[ADMIN]", "§c[ADMIN] Player§f", True),
            ("[ADMIN]", "§b[MVP§c+§b] Player", False),
            ("[ADMIN]", "§c[ADMIN] Other", False),
            ("[MVP+]", "§b[MVP§c+§b] player", True),
            ("NON", "§7Player", True),
            ("NON", "§a[VIP] Player", False),
        )
        for rank, text, expected in cases:
            with self.subTest(rank=rank, text=text):
                query = player_filter(rank, "Player")
                assert query is not None
                self.assertEqual(
                    bool(re.search(query["$regex"], text, re.IGNORECASE)), expected
                )
        self.assertEqual(player_filter(None, "Player"), make_playername_regex("Player"))

    def test_player_filter_is_none_without_a_rank_or_name(self) -> None:
        self.assertIsNone(player_filter(None, None))
        self.assertIsNone(player_filter(None, ""))
        self.assertEqual(player_filter("NON", None), make_rank_regex("NON"))

    async def test_non_object_query_gets_an_error_without_a_database_call(self) -> None:
        cog = ItemDBCog(support.make_bot())
        inter = support.make_inter()
        with patch.object(cog.item_db, "find_one") as search:
            await cog.do_search_command(inter, [])
        search.assert_not_awaited()
        self.assertEqual(support.error_title(inter), "Invalid Query")

    async def test_raw_search_rejects_users_other_than_the_owner(self) -> None:
        cog = ItemDBCog(support.make_bot(is_owner=AsyncMock(return_value=False)))
        inter = support.make_inter()
        with patch.object(cog.item_db, "find_one") as search:
            await cog.search.callback(cog, inter, '{"$where": "sleep(1000)"}')
        search.assert_not_awaited()
        self.assertEqual(support.error_title(inter), "Not Owner")

    async def test_soul_pipeline_keeps_the_query_and_rank_grouping(self) -> None:
        query = {"itemId": "CAKE_SOUL"}
        pipeline = soul_rank_pipeline(query)
        self.assertEqual(pipeline[0], {"$match": query})
        self.assertEqual(
            pipeline[3], {"$group": {"_id": "$captured_rank", "count": {"$sum": 1}}}
        )

    async def item_embed(self, bulk: AsyncMock, **fields: object) -> disnake.Embed:
        """Build the embed of a plain item with the given fields added."""
        item: Document = {
            "_id": "item",
            "itemId": "TEST_MEMENTO",
            "previousOwners": [],
            "currentOwner": {"playerUuid": "player"},
            "lastChecked": 1700000000000,
            **fields,
        }
        with patch("skypixel.commands.item_views.mojang.bulk", bulk):
            return await make_item_embed(item)

    async def test_item_embed_keeps_the_owner_and_timestamps(self) -> None:
        embed = await self.item_embed(
            AsyncMock(return_value={}),
            coflUid="cofl",
            friendlyName="§cMemento",
            rarity="SPECIAL",
            start=1700000000000,
        )
        self.assertEqual(embed.title, "Memento")
        self.assertEqual(embed.author.name, "player")
        self.assertEqual(embed.fields[0].value, "item\n-# **Cofl UID:** cofl")
        self.assertIn("<t:1700000000:d>", field_value(embed, 1))

    async def test_failed_owner_lookup_still_builds_the_item_embed(self) -> None:
        bulk = AsyncMock(side_effect=RuntimeError("player api down"))
        with self.assertLogs("skypixel.commands.item_views", level="ERROR"):
            embed = await self.item_embed(bulk)
        self.assertEqual(embed.author.name, "player")

    async def test_missing_item_fields_show_as_unknown(self) -> None:
        embed = await self.item_embed(
            AsyncMock(return_value={}),
            previousOwners=[{"owner": {"playerUuid": "old"}}],
            lastChecked={},
        )
        self.assertIn("Cofl UID:** unknown", field_value(embed, 0))
        self.assertIn("since unknown", field_value(embed, 1))
        self.assertIn("last seen unknown", field_value(embed, 1))
        self.assertEqual(embed.fields[2].value, "old (unknown - unknown)")


class ViewTests(unittest.IsolatedAsyncioTestCase):
    def soul_view(self, count: int, load: AsyncMock) -> tuple[SoulSearchView, Mock]:
        """Return a soul view and the cursor it loads each soul from."""
        cursor = Mock(next=load)
        cursor.sort.return_value = cursor
        view = SoulSearchView(
            {}, count, disnake.Embed(), Mock(find=Mock(return_value=cursor)), Mock()
        )
        self.addCleanup(view.stop)
        return view, cursor

    async def test_soul_buttons_defer_and_serialize_concurrent_page_loads(self) -> None:
        started, release = asyncio.Event(), asyncio.Event()

        async def item() -> Document:
            return {"_id": str(cursor.skip.call_args.args[0])}

        async def embed(data: Document) -> disnake.Embed:
            if data["_id"] == "1":
                started.set()
                await release.wait()
            return disnake.Embed(title=data["_id"])

        def interaction() -> Mock:
            return Mock(
                response=Mock(defer=AsyncMock()),
                edit_original_message=AsyncMock(),
            )

        view, cursor = self.soul_view(3, AsyncMock(side_effect=item))
        first_inter, second_inter = interaction(), interaction()
        with patch("skypixel.commands.item_views.make_item_embed", side_effect=embed):
            first = asyncio.create_task(view.next.callback(first_inter))
            await asyncio.wait_for(started.wait(), timeout=1)
            second = asyncio.create_task(view.next.callback(second_inter))
            await asyncio.sleep(0)
            second_inter.response.defer.assert_awaited_once()
            self.assertEqual(view.index, 1)
            release.set()
            await asyncio.gather(first, second)
        self.assertEqual(view.embed_cache[1].title, "1")
        self.assertEqual(view.embed_cache[2].title, "2")
        self.assertTrue(view.next.disabled)

    async def test_a_failed_page_load_does_not_skip_a_soul(self) -> None:
        load = AsyncMock(side_effect=RuntimeError("database down"))
        view, _ = self.soul_view(3, load)
        inter = Mock(response=Mock(defer=AsyncMock()))
        with self.assertRaisesRegex(RuntimeError, "database down"):
            await view.next.callback(inter)
        self.assertEqual(view.index, 0)

    async def test_removed_soul_disables_the_end_of_the_result_list(self) -> None:
        view, _ = self.soul_view(2, AsyncMock(side_effect=StopAsyncIteration))
        view.index = 1
        self.assertIsNone(await view.get_current_embed())
        # Both souls are gone, so the view steps back through each index.
        self.assertEqual((view.index, view.count), (0, 0))
        self.assertTrue(view.next.disabled)
        self.assertTrue(view.previous.disabled)

    async def test_removed_soul_shows_the_last_soul_that_exists(self) -> None:
        load = AsyncMock(side_effect=[StopAsyncIteration, {"_id": "a"}])
        view, _ = self.soul_view(2, load)
        view.index = 1
        with patch(
            "skypixel.commands.item_views.make_item_embed", return_value=disnake.Embed()
        ):
            embed = await view.get_current_embed()
        assert embed is not None
        self.assertEqual(embed.footer.text, "Item 1/1")
        self.assertEqual((view.index, view.count), (0, 1))

    async def test_soul_page_cache_has_a_size_limit(self) -> None:
        view, cursor = self.soul_view(5, AsyncMock(return_value={"_id": "item"}))
        view.cache_limit = 2
        with patch(
            "skypixel.commands.item_views.make_item_embed", return_value=disnake.Embed()
        ):
            for index in range(5):
                view.index = index
                await view.get_current_embed()
        self.assertEqual(
            cursor.sort.call_args.args[0],
            [("extraAttributes.captured_date", -1), ("_id", 1)],
        )
        self.assertEqual(set(view.embed_cache), {3, 4})

    async def test_another_user_cannot_click_the_view(self) -> None:
        view = OwnedView(Mock(user="owner"))
        inter = Mock(user="someone", response=Mock(send_message=AsyncMock()))
        self.assertFalse(await view.interaction_check(inter))
        self.assertTrue(await view.interaction_check(Mock(user="owner")))
        self.assertTrue(inter.response.send_message.call_args.kwargs["ephemeral"])
        view.stop()

    async def test_timeout_disables_buttons_and_edits_the_message(self) -> None:
        inter = Mock(user="owner", edit_original_message=AsyncMock())
        view = OwnedView(inter)
        # disnake types add_item with a bare Item, so pyright sees Item[Unknown].
        view.add_item(  # pyright: ignore[reportUnknownMemberType]
            disnake.ui.Button[OwnedView](label="Next")
        )
        await view.on_timeout()
        button = view.children[0]
        assert isinstance(button, disnake.ui.Button)
        self.assertTrue(button.disabled)
        inter.edit_original_message.assert_awaited_once_with(view=view)
        view.stop()

    async def test_rank_buttons_cannot_move_outside_the_page_list(self) -> None:
        inter = Mock(user="owner", response=Mock(edit_message=AsyncMock()))
        view = RankListView([disnake.Embed(title="Only page")], inter)
        await view.previous.callback(inter)
        self.assertEqual(view.page, 0)
        await view.next.callback(inter)
        self.assertEqual(view.page, 0)
        view.stop()
