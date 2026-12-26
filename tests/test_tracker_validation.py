import unittest
from unittest.mock import patch

import tests.support as support
from skypixel import subscriptions
from skypixel.trackers import firesaletracker, ranktracker, zonetracker


class RankValidationTests(unittest.IsolatedAsyncioTestCase):
    async def test_different_partial_lists_reset_confirmation_and_keep_channel_counts(
        self,
    ) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        self.addCleanup(ranktracker.POI_UUIDS.clear)
        before: dict[str, ranktracker.PlayerRank] = {
            str(i): {"name": f"P{i}", "rank": "youtube"} for i in range(6)
        }
        cog.data.data = before
        snapshots = [{str(i): before[str(i)]} for i in range(3)]
        with (
            patch.object(cog, "do_watchlist"),
            patch.object(
                ranktracker,
                "get_player_ranks",
                side_effect=snapshots + [snapshots[-1]] * 2,
            ),
            patch.object(ranktracker, "invalidate_rank_lists") as invalidate,
            patch.object(ranktracker, "edit_stat_channels") as counts,
            patch.object(cog, "on_rank_remove", return_value=[]) as remove,
            self.assertLogs(ranktracker.logger, level="ERROR"),
        ):
            for _ in snapshots:
                ranktracker.POI_UUIDS.clear()
                await cog.poll()
                self.assertEqual(cog.shrunken_polls, 1)
                self.assertLessEqual(set(before), ranktracker.POI_UUIDS)
            self.assertEqual(cog.data.data, before)
            remove.assert_not_called()
            counts.assert_not_awaited()
            await cog.poll()
            counts.assert_not_awaited()
            await cog.poll()
        self.assertEqual(invalidate.call_count, 4)
        self.assertEqual(remove.call_count, 5)
        self.assertEqual(cog.data.data, snapshots[-1])
        counts.assert_awaited_once_with(cog.bot, snapshots[-1])
        self.assertEqual(cog.shrunken_polls, 0)
        self.assertIsNone(cog.shrunken_changes)

    async def test_first_rank_poll_saves_the_players_without_alerts(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        lists = {
            "staff": [{"id": "a", "name": "Alice"}],
            "innit": [{"id": "b", "name": "Bob"}],
        }
        channels = {"staff": {1: "staff"}, "special": {2: "special"}}
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", None),
            patch.object(ranktracker, "RANK_LIST_CACHE_TIME", float("-inf")),
            patch.object(ranktracker, "POI_UUIDS", {"old"}),
            patch.object(ranktracker.http, "get_json", return_value=lists),
            patch.object(
                subscriptions, "_current", subscriptions.Subscriptions(rank=channels)
            ),
        ):
            await cog.poll()
            self.assertEqual(ranktracker.get_cached_rank_count("staff"), 1)
            self.assertEqual(ranktracker.POI_UUIDS, {"a", "b"})
        self.assertEqual(support.queued_alerts(cog.bot.database), [])
        self.assertEqual(
            cog.data.data,
            {
                "a": {"rank": "staff", "name": "Alice"},
                "b": {"rank": "innit", "name": "Bob"},
            },
        )

    async def test_unconfirmed_partial_lists_are_refetched_and_not_counted(
        self,
    ) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.data.data = {str(i): {"name": f"P{i}", "rank": "staff"} for i in range(6)}
        partial = {"staff": [{"id": "0", "name": "P0"}]}
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", None),
            patch.object(ranktracker, "POI_UUIDS", set[str]()),
            patch.object(ranktracker.http, "get_json", return_value=partial) as fetch,
            self.assertLogs(ranktracker.logger, level="ERROR"),
        ):
            for polls in (1, 2):
                await cog.poll()
                self.assertEqual(fetch.await_count, polls)
                self.assertIsNone(ranktracker.get_cached_rank_count("staff"))
                self.assertEqual(support.queued_alerts(cog.bot.database), [])
                self.assertEqual(len(cog.data), 6)

    async def test_healthy_response_resets_pending_rank_removals(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        before: dict[str, ranktracker.PlayerRank] = {
            str(i): {"name": f"P{i}", "rank": "youtube"} for i in range(6)
        }
        after = {"0": before["0"]}
        cog.data.data = before
        with (
            patch.object(cog, "do_watchlist"),
            patch.object(
                ranktracker, "get_player_ranks", side_effect=[after, before, after]
            ),
            patch.object(ranktracker, "invalidate_rank_lists"),
            patch.object(ranktracker, "edit_stat_channels"),
            patch.object(cog, "on_rank_remove", return_value=[]) as remove,
            self.assertLogs(ranktracker.logger, level="ERROR"),
        ):
            await cog.poll()
            await cog.poll()
            self.assertEqual(cog.shrunken_polls, 0)
            self.assertIsNone(cog.shrunken_changes)
            await cog.poll()
        remove.assert_not_called()
        self.assertEqual(cog.shrunken_polls, 1)
        self.assertEqual(cog.data.data, before)


class ZoneTests(unittest.IsolatedAsyncioTestCase):
    async def test_new_zones_are_listed_in_order(self) -> None:
        cog = zonetracker.ZoneTrackerCog(support.make_bot())
        alert = cog.on_new_zone({f"zone_{letter}" for letter in "hgfedcba"})[0]
        listed = str(alert.embeds[0].get("description")).split("```")[1].split()
        self.assertEqual(listed, [f"zone_{letter}" for letter in "abcdefgh"])


class FireSaleInitializationTests(unittest.IsolatedAsyncioTestCase):
    async def test_empty_first_poll_is_saved_and_a_later_sale_is_announced(
        self,
    ) -> None:
        cog = firesaletracker.FireSaleTrackerCog(support.make_bot())
        sale = {"amount": 1, "price": 1, "start": 1000, "end": 2000}
        with (
            patch.object(
                firesaletracker, "get_fire_sales", side_effect=[{}, {"NEW": sale}]
            ),
            patch.object(cog.uploads, "schedule_flush"),
            patch.object(
                cog.data.database, "save", wraps=cog.data.database.save
            ) as save,
        ):
            await cog.poll()
            self.assertTrue(cog.data.exists)
            save.assert_awaited_once_with("firesales", {}, [])
            restarted = firesaletracker.FireSaleTrackerCog(cog.bot)
            self.assertTrue(restarted.data.exists)
            self.assertEqual(support.queued_alerts(cog.bot.database), [])
            await cog.poll()
        alerts = support.queued_alerts(cog.bot.database)
        self.assertEqual(len(alerts), len(subscriptions.current().fire_sale))
        self.assertEqual(alerts[0].embeds[0].get("title"), "New Fire Sale Added!")
        self.assertIn("NEW", cog.data)

    async def test_failed_empty_first_save_keeps_initialization_pending(self) -> None:
        cog = firesaletracker.FireSaleTrackerCog(support.make_bot())
        with (
            patch.object(firesaletracker, "get_fire_sales", return_value={}),
            patch.object(cog.uploads, "schedule_flush"),
            support.fail_next_save(cog.bot.database, OSError()),
        ):
            with self.assertRaises(OSError):
                await cog.poll()
            self.assertFalse(cog.data.exists)
            await cog.poll()
        self.assertTrue(cog.data.exists)
