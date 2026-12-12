# pyright: reportPrivateUsage=false
import asyncio
import threading
import time
import unittest
from types import SimpleNamespace
from typing import cast
from unittest.mock import AsyncMock, Mock, patch

import bson
from curl_cffi.requests.exceptions import HTTPError
from dns.resolver import LifetimeTimeout

import tests.support as support
from skypixel import app, subscriptions
from skypixel.clients import http, minecraft, mojang
from skypixel.domain.types import JSON, Document
from skypixel.storage import mongo
from skypixel.storage.database import TrackerState
from skypixel.storage.mongo import flush_queue
from skypixel.trackers import (
    alphatracker,
    auctionhouse,
    firesaletracker,
    jobtracker,
    motdtracker,
    ranktracker,
)
from skypixel.trackers.base import PollingCog
from skypixel.trackers.status import StatusUpdaterCog


class ProbeCog(PollingCog):
    async def poll(self) -> None:
        await asyncio.Future()


class PollingTests(unittest.IsolatedAsyncioTestCase):
    async def test_rank_status_uses_cached_special_rank_lists(self) -> None:
        bot = Mock(change_presence=AsyncMock(), guilds=[])
        cog = StatusUpdaterCog(bot)
        players = [{"id": "one", "name": "One"}, {"id": "two", "name": "Two"}]
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", {"staff": players}),
            patch.object(ranktracker, "RANK_LIST_CACHE_TIME", time.monotonic()),
            patch.object(
                ranktracker, "get_rank_counts", new_callable=AsyncMock
            ) as counts,
        ):
            await cog._rank_status("staff")
        counts.assert_not_awaited()
        activity = bot.change_presence.await_args.kwargs["activity"]
        self.assertEqual(activity.state, "Tracking 2 [ዞ] players")

    async def test_rank_status_handles_an_empty_special_rank(self) -> None:
        bot = Mock(change_presence=AsyncMock(), guilds=[])
        cog = StatusUpdaterCog(bot)
        with (
            patch.object(
                ranktracker,
                "RANK_LIST_CACHE",
                cast("ranktracker.RankLists", {"staff": []}),
            ),
            patch.object(ranktracker, "RANK_LIST_CACHE_TIME", time.monotonic()),
            patch.object(
                ranktracker, "get_rank_counts", new_callable=AsyncMock
            ) as counts,
        ):
            await cog._rank_status("youtube")
        counts.assert_not_awaited()
        activity = bot.change_presence.await_args.kwargs["activity"]
        self.assertEqual(activity.state, "Tracking 0 [YOUTUBE] players")

    async def test_rank_status_uses_counts_without_a_fresh_rank_list(self) -> None:
        caches: tuple[ranktracker.RankLists | None, ...] = (None, {"staff": []})
        for rank_lists in caches:
            with self.subTest(cache=rank_lists):
                bot = Mock(change_presence=AsyncMock())
                cog = StatusUpdaterCog(bot)
                with (
                    patch.object(ranktracker, "RANK_LIST_CACHE", rank_lists),
                    patch.object(ranktracker, "RANK_LIST_CACHE_TIME", float("-inf")),
                    patch.object(
                        ranktracker, "get_rank_lists", new_callable=AsyncMock
                    ) as lists,
                    patch.object(
                        ranktracker, "get_rank_counts", return_value={"staff": 3}
                    ) as counts,
                ):
                    await cog._rank_status("staff")
                lists.assert_not_awaited()
                counts.assert_awaited_once_with()
                activity = bot.change_presence.await_args.kwargs["activity"]
                self.assertEqual(activity.state, "Tracking 3 [ዞ] players")

    async def test_rank_status_uses_lists_older_than_the_tracker_ttl(self) -> None:
        bot = Mock(change_presence=AsyncMock())
        cog = StatusUpdaterCog(bot)
        age = ranktracker.RANK_LIST_CACHE_TTL_SECONDS + 60
        with (
            patch.object(
                ranktracker,
                "RANK_LIST_CACHE",
                {"staff": [{"id": "a", "name": "A"}, {"id": "b", "name": "B"}]},
            ),
            patch.object(ranktracker, "RANK_LIST_CACHE_TIME", time.monotonic() - age),
            patch.object(
                ranktracker, "get_rank_counts", new_callable=AsyncMock
            ) as counts,
        ):
            self.assertIsNone(ranktracker._fresh_rank_lists())
            await cog._rank_status("staff")
        counts.assert_not_awaited()
        activity = bot.change_presence.await_args.kwargs["activity"]
        self.assertEqual(activity.state, "Tracking 2 [ዞ] players")

    async def test_rank_status_shows_zero_for_a_rank_missing_from_counts(self) -> None:
        bot = Mock(change_presence=AsyncMock())
        cog = StatusUpdaterCog(bot)
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", None),
            patch.object(ranktracker, "get_rank_counts", return_value={"staff": 3}),
        ):
            await cog._rank_status("youtube")
        activity = bot.change_presence.await_args.kwargs["activity"]
        self.assertEqual(activity.state, "Tracking 0 [YOUTUBE] players")

    async def test_rank_counts_reject_a_malformed_response(self) -> None:
        malformed: tuple[JSON, ...] = ([], {"staff": "3"})
        for data in malformed:
            with self.subTest(data=data):
                with (
                    patch.object(http, "get_json", return_value=data),
                    self.assertRaises(ValueError),
                ):
                    await ranktracker.get_rank_counts()

    async def test_rank_status_reports_rank_count_errors(self) -> None:
        cog = StatusUpdaterCog(Mock())
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", None),
            patch.object(
                ranktracker, "get_rank_counts", side_effect=HTTPError("Timed out")
            ),
            self.assertRaisesRegex(HTTPError, "Timed out"),
        ):
            await cog._rank_status("staff")

    async def test_status_failure_does_not_stop_the_rotation(self) -> None:
        bot = Mock(change_presence=AsyncMock(), guilds=[])
        cog = StatusUpdaterCog(bot)
        cog.index = 2
        with patch.object(cog, "_rank_status", side_effect=[OSError, None]) as rank:
            with self.assertRaises(OSError):
                await cog.poll()
            await cog.poll()
        self.assertEqual(
            [call.args[0] for call in rank.await_args_list], ["staff", "youtube"]
        )
        cog.index = 15
        with patch.object(cog, "_item_count_status", new_callable=AsyncMock):
            await cog.poll()
        self.assertEqual(cog.index, 0)
        await cog.poll()
        bot.change_presence.assert_awaited_once()

    async def test_status_update_skips_when_gateway_transport_is_closing(self) -> None:
        from aiohttp import ClientConnectionResetError

        bot = Mock(
            change_presence=AsyncMock(
                side_effect=ClientConnectionResetError(
                    "Cannot write to closing transport"
                )
            ),
            guilds=[],
            ws=SimpleNamespace(open=True, socket=SimpleNamespace(closed=False)),
        )
        cog = StatusUpdaterCog(bot)
        with self.assertLogs("skypixel.trackers.status", level="WARNING") as logs:
            await cog.poll()
        bot.change_presence.assert_awaited_once()
        self.assertEqual(cog.index, 1)
        self.assertIn("reconnecting", logs.output[0])

    async def test_status_update_skips_when_gateway_socket_is_closed(self) -> None:
        bot = Mock(
            change_presence=AsyncMock(),
            guilds=[],
            ws=SimpleNamespace(open=False, socket=SimpleNamespace(closed=True)),
        )
        cog = StatusUpdaterCog(bot)
        with self.assertLogs("skypixel.trackers.status", level="WARNING") as logs:
            await cog.poll()
        bot.change_presence.assert_not_awaited()
        self.assertEqual(cog.index, 1)
        self.assertIn("reconnecting", logs.output[0])

    async def test_reconnect_keeps_one_task(self) -> None:
        cog = ProbeCog(support.make_bot())
        await cog.on_ready()
        task = cog.task
        await cog.on_ready()
        self.assertIs(cog.task, task)
        await cog.close()
        assert task is not None
        self.assertTrue(task.cancelled())
        self.assertIsNone(cog.task)

    async def test_close_waits_for_poll_cleanup(self) -> None:
        started, stopped = asyncio.Event(), asyncio.Event()
        cog = ProbeCog(support.make_bot())

        async def poll() -> None:
            started.set()
            try:
                await asyncio.Future()
            finally:
                stopped.set()

        async def close_resources() -> None:
            self.assertTrue(stopped.is_set())

        cog.poll = poll
        cog.close_resources = close_resources
        await cog.on_ready()
        await started.wait()
        await asyncio.wait_for(cog.close(), timeout=1)
        await cog.close()
        await cog.on_ready()
        self.assertIsNone(cog.task)

    async def test_poll_error_does_not_stop_the_tracker(self) -> None:
        cog = ProbeCog(support.make_bot())
        cog._logger = Mock()
        complete = asyncio.Event()
        attempts = 0

        async def poll() -> None:
            nonlocal attempts
            attempts += 1
            if attempts == 1:
                raise ValueError("bad response")
            complete.set()
            await asyncio.Future()

        cog.poll = poll
        with patch("skypixel.trackers.base.asyncio.sleep", new_callable=AsyncMock):
            await cog.on_ready()
            await asyncio.wait_for(complete.wait(), timeout=1)
            await cog.close()
        self.assertEqual(attempts, 2)
        cog._logger.exception.assert_called_once()

    def test_poll_intervals_match_the_existing_bot(self) -> None:
        expected = {
            "AlphaTrackerCog": 240,
            "FireSaleTrackerCog": 120,
            "JobTrackerCog": 1800,
            "MotdTrackerCog": 240,
            "RankTrackerCog": 240,
            "StatusUpdaterCog": 20,
            "VersionTrackerCog": 120,
            "ZoneTrackerCog": 12000,
        }
        cogs = {cog.__name__: cog for cog in app.load_cogs()}
        for name, interval in expected.items():
            cog_type = cogs[name]
            assert issubclass(cog_type, PollingCog)
            self.assertEqual(cog_type.interval, interval)


class RankCacheTests(unittest.IsolatedAsyncioTestCase):
    async def test_rank_lookup_keeps_the_player_lists(self) -> None:
        response = Mock(json=Mock(return_value={"rankname": "[ADMIN] Player"}))
        no_players: ranktracker.RankLists = {"staff": []}
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", no_players),
            patch.object(ranktracker.http, "get", return_value=response),
        ):
            self.assertEqual(await ranktracker.get_rankname("Player"), "[ADMIN] Player")
            self.assertEqual(ranktracker.RANK_LIST_CACHE, {"staff": []})

    async def test_concurrent_rank_lookups_share_one_request(self) -> None:
        response = Mock(
            status_code=200, json=Mock(return_value={"rankname": "[MVP+] Player"})
        )
        with patch.object(
            ranktracker.http, "get", new_callable=AsyncMock, return_value=response
        ) as fetch:
            names = await asyncio.gather(
                ranktracker.get_rankname("a" * 32), ranktracker.get_rankname("A" * 32)
            )
        self.assertEqual(names, ["[MVP+] Player", "[MVP+] Player"])
        fetch.assert_awaited_once()

    async def test_unchanged_watchlist_keeps_the_player_lists(self) -> None:
        state: TrackerState[ranktracker.WatchEntry] = TrackerState(
            support.make_database(), "rankwatchlist"
        )
        no_players: ranktracker.RankLists = {"staff": []}
        state.data = {"a": "same"}
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.watch_list = state
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", no_players),
            patch.object(
                ranktracker, "get_rankname", new_callable=AsyncMock, return_value="same"
            ),
        ):
            await cog.do_watchlist()
            self.assertEqual(ranktracker.RANK_LIST_CACHE, {"staff": []})

    async def test_rate_limit_stops_the_watchlist_without_changing_players(
        self,
    ) -> None:
        state: TrackerState[ranktracker.WatchEntry] = TrackerState(
            support.make_database(), "rankwatchlist"
        )
        state.data = {"first": "same", "second": "same"}
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.watch_list = state
        error = HTTPError("Rate limited", response=Mock(status_code=429))
        with patch.object(
            ranktracker, "get_rankname", new_callable=AsyncMock, side_effect=error
        ) as get:
            await cog.do_watchlist()
        get.assert_awaited_once_with("first")
        self.assertEqual(state.data, {"first": "same", "second": "same"})

    async def test_unknown_watched_player_logs_a_warning_not_an_error(
        self,
    ) -> None:
        state: TrackerState[ranktracker.WatchEntry] = TrackerState(
            support.make_database(), "rankwatchlist"
        )
        state.data = {"first": {"name": "First", "rankname": None}}
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.watch_list = state
        with (
            patch.object(
                ranktracker,
                "get_rankname",
                new_callable=AsyncMock,
                side_effect=mojang.PlayerNotFound("first"),
            ),
            self.assertLogs(ranktracker.logger, level="WARNING") as logs,
        ):
            await cog.do_watchlist()
        self.assertEqual([record.levelname for record in logs.records], ["WARNING"])
        self.assertEqual(state.data, {"first": {"name": "First", "rankname": None}})

    async def test_invalidation_during_a_fetch_expires_the_fetched_lists(self) -> None:
        data: ranktracker.RankLists = {"staff": [{"id": "abc", "name": "Player"}]}

        async def fetch(url: str, **_kwargs: object) -> ranktracker.RankLists:
            ranktracker.invalidate_rank_lists()
            return data

        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", None),
            patch.object(ranktracker, "RANK_LIST_GENERATION", 0),
            patch.object(ranktracker, "RANK_LIST_CACHE_LOCK", asyncio.Lock()),
            patch.object(ranktracker.http, "get_json", side_effect=fetch) as get,
            patch.object(ranktracker, "edit_stat_channels", new_callable=AsyncMock),
        ):
            self.assertEqual(await ranktracker.get_rank_lists(), data)
            await ranktracker.get_rank_lists()
        self.assertEqual(get.await_count, 2)

    async def test_empty_rank_response_does_not_replace_the_cache(self) -> None:
        cached = {"staff": [{"id": "abc", "name": "Player"}]}
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", cached),
            patch.object(ranktracker, "RANK_LIST_CACHE_TIME", 0),
            patch.object(ranktracker, "time", SimpleNamespace(monotonic=lambda: 86401)),
            patch.object(ranktracker, "RANK_LIST_CACHE_LOCK", asyncio.Lock()),
            patch.object(
                ranktracker.http,
                "get_json",
                new_callable=AsyncMock,
                return_value={},
            ),
        ):
            with self.assertRaises(ValueError):
                await ranktracker.get_rank_lists()
            self.assertEqual(ranktracker.RANK_LIST_CACHE, cached)

    async def test_concurrent_reads_fetch_once_and_do_not_mutate_the_cache(
        self,
    ) -> None:
        data = {"staff": [{"id": "abc", "name": "Player"}]}
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", None),
            patch.object(ranktracker, "RANK_LIST_CACHE_TIME", 0.0),
            patch.object(ranktracker, "RANK_LIST_CACHE_LOCK", asyncio.Lock()),
            patch.object(
                ranktracker.http,
                "get_json",
                new_callable=AsyncMock,
                return_value=data,
            ) as fetch,
            patch.object(ranktracker, "edit_stat_channels", new_callable=AsyncMock),
        ):
            snapshots = await asyncio.gather(
                ranktracker.get_rank_lists(), ranktracker.get_rank_lists()
            )
            snapshots[0]["staff"][0]["name"] = "Changed"
            self.assertEqual(ranktracker.RANK_LIST_CACHE, data)
            self.assertEqual(snapshots[1]["staff"][0]["name"], "Player")
            assert ranktracker.RANK_LIST_CACHE is not None
            self.assertNotIn("special", ranktracker.RANK_LIST_CACHE)
        fetch.assert_awaited_once()

    async def test_rank_cache_expires_after_its_ttl(self) -> None:
        cached = {"staff": [{"id": "abc", "name": "Player"}]}
        ttl = ranktracker.RANK_LIST_CACHE_TTL_SECONDS
        with (
            patch.object(ranktracker, "RANK_LIST_CACHE", cached),
            patch.object(ranktracker, "RANK_LIST_CACHE_TIME", 100.0),
            patch.object(
                ranktracker,
                "time",
                SimpleNamespace(monotonic=lambda: 100.0 + ttl - 1),
            ),
            patch.object(ranktracker.http, "get_json", new_callable=AsyncMock) as fetch,
            patch.object(ranktracker, "edit_stat_channels", new_callable=AsyncMock),
        ):
            self.assertEqual(await ranktracker.get_rank_lists(), cached)
            fetch.assert_not_awaited()
            ranktracker.time.monotonic = lambda: 100.0 + ttl
            fetch.return_value = {"staff": []}
            self.assertEqual(await ranktracker.get_rank_lists(), {"staff": []})
            fetch.assert_awaited_once()

    async def test_channel_counts_do_not_add_a_synthetic_player_rank(self) -> None:
        data: ranktracker.RankLists = {"innit": [{"id": "abc", "name": "Player"}]}
        bot = Mock(get_channel=Mock(return_value=None))
        # An uncached channel (such as an archived thread) is skipped quietly.
        with self.assertNoLogs(ranktracker.logger, level="ERROR"):
            await ranktracker.edit_stat_channels(bot, data)
        self.assertEqual(set(data), {"innit"})

    async def test_watchlist_can_remove_more_than_one_player(self) -> None:
        state: TrackerState[ranktracker.WatchEntry] = TrackerState(
            support.make_database(), "rankwatchlist"
        )
        state.data = {"a": "old", "b": "old"}
        state.remove_and_save = AsyncMock(wraps=state.remove_and_save)
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.watch_list = state
        with (
            patch.object(
                ranktracker, "get_rankname", new_callable=AsyncMock, return_value="new"
            ),
        ):
            await cog.do_watchlist()
        self.assertEqual(state.to_dict(), {})
        self.assertEqual(state.remove_and_save.await_count, 2)

    async def test_watchlist_scan_keeps_an_entry_changed_during_lookup(self) -> None:
        state: TrackerState[ranktracker.WatchEntry] = TrackerState(
            support.make_database(), "rankwatchlist"
        )
        old: ranktracker.WatchEntry = {"rankname": None, "name": "A", "added_by": 1}
        new: ranktracker.WatchEntry = {"rankname": None, "name": "A", "added_by": 2}
        state.data = {"a": old}
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.watch_list = state

        async def lookup(uuid: str) -> str:
            # An unwatch and a new watch land while the rank is fetched.
            state.data = {"a": new}
            return "rank"

        with patch.object(ranktracker, "get_rankname", side_effect=lookup):
            await cog.do_watchlist()
        self.assertEqual(state.to_dict(), {"a": new})

    async def test_rank_poll_falls_back_to_raw_uuids_on_429(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        before: dict[str, ranktracker.PlayerRank] = {
            "u1": {"name": "Alice", "rank": "youtube"},
            "u2": {"name": "Bob", "rank": "staff"},
        }
        cog.data.data = before
        rate_limit = ranktracker.HTTPError("429", response=Mock(status_code=429))
        raw = {"staff": ["u1", "u3", "u4"]}
        with (
            patch.object(cog, "do_watchlist", new_callable=AsyncMock),
            patch.object(ranktracker, "get_player_ranks", side_effect=rate_limit),
            patch.object(
                ranktracker.http,
                "get_json",
                new_callable=AsyncMock,
                return_value=raw,
            ) as get_raw,
            patch.object(
                ranktracker.mojang,
                "bulk",
                new_callable=AsyncMock,
                return_value={"u3": SimpleNamespace(id="u3", name="Charlie")},
            ) as mojang_bulk,
            patch.object(cog, "on_rank_add", return_value=[]) as add,
            patch.object(cog, "on_rank_remove", return_value=[]) as remove,
            patch.object(cog, "on_rank_change", return_value=[]) as change,
            patch.object(cog, "on_name_change", return_value=[]) as rename,
            patch.object(cog, "update_stat_channels", new_callable=AsyncMock) as stats,
            patch.object(ranktracker, "POI_UUIDS", set[str]()),
            self.assertLogs(ranktracker.logger, level="WARNING"),
        ):
            await cog.poll()
            self.assertEqual(ranktracker.POI_UUIDS, {"u1", "u3", "u4"})
        get_raw.assert_awaited_once_with(ranktracker.RAW_URL)
        mojang_bulk.assert_awaited_once_with(["u3", "u4"])
        change.assert_called_once_with("u1", "Alice", "youtube", "staff")
        add.assert_called_once_with("u3", "Charlie", "staff")
        remove.assert_called_once_with("u2", "Bob", "staff")
        rename.assert_not_called()
        stats.assert_awaited_once()
        self.assertEqual(
            cog.data.to_dict(),
            {
                "u1": {"name": "Alice", "rank": "staff"},
                "u3": {"name": "Charlie", "rank": "staff"},
            },
        )

    async def test_raw_rank_fallback_defers_new_players_when_bulk_fails(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.data.data = {"u1": {"name": "Alice", "rank": "youtube"}}
        rate_limit = ranktracker.HTTPError("429", response=Mock(status_code=429))
        with (
            patch.object(
                ranktracker.http,
                "get_json",
                new_callable=AsyncMock,
                return_value={"staff": ["u1", "u3"]},
            ),
            patch.object(
                ranktracker.mojang,
                "bulk",
                new_callable=AsyncMock,
                side_effect=rate_limit,
            ),
            patch.object(ranktracker, "POI_UUIDS", set[str]()),
            self.assertLogs(ranktracker.logger, level="WARNING"),
        ):
            player_ranks = await cog._get_raw_player_ranks()
        self.assertEqual(player_ranks, {"u1": {"name": "Alice", "rank": "staff"}})

    async def test_rank_poll_reraises_429_when_local_ranks_are_empty(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.data.data = {}
        rate_limit = ranktracker.HTTPError("429", response=Mock(status_code=429))
        with (
            patch.object(cog, "do_watchlist", new_callable=AsyncMock),
            patch.object(ranktracker, "get_player_ranks", side_effect=rate_limit),
        ):
            with self.assertRaises(ranktracker.HTTPError):
                await cog.poll()

    async def test_rank_poll_reraises_non_429_http_errors(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.data.data = {"u1": {"name": "Alice", "rank": "youtube"}}
        server_error = ranktracker.HTTPError("502", response=Mock(status_code=502))
        with (
            patch.object(cog, "do_watchlist", new_callable=AsyncMock),
            patch.object(ranktracker, "get_player_ranks", side_effect=server_error),
        ):
            with self.assertRaises(ranktracker.HTTPError):
                await cog.poll()


class TrackerStateTests(unittest.IsolatedAsyncioTestCase):
    async def test_failed_fire_sale_save_keeps_the_sale_for_retry(self) -> None:
        cog = firesaletracker.FireSaleTrackerCog(support.make_bot())
        cog.data.data = {"OLD": {"amount": 1}}
        sale = {"amount": 1, "price": 1, "start": 1000, "end": 10**15}
        with (
            patch.object(firesaletracker, "get_fire_sales", return_value={"NEW": sale}),
            patch.object(
                subscriptions,
                "_current",
                subscriptions.Subscriptions(fire_sale={1: "ping"}),
            ),
            patch.object(cog.uploads, "flush", new_callable=AsyncMock),
            support.fail_saves(cog.bot.database, OSError()),
        ):
            with self.assertRaises(OSError):
                await cog.poll()
            self.assertNotIn("NEW", cog.data)
            self.assertEqual(support.queued_alerts(cog.bot.database), [])
            await cog.poll()
            await cog.poll()
        self.assertIn("NEW", cog.data)
        self.assertEqual(len(support.queued_alerts(cog.bot.database)), 1)

    async def test_failed_rank_save_queues_each_alert_once_on_retry(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        before: dict[str, ranktracker.PlayerRank] = {
            "player": {"name": "Before", "rank": "youtube"}
        }
        after: dict[str, ranktracker.PlayerRank] = {
            "player": {"name": "After", "rank": "staff"}
        }
        cog.data.data = before
        channels = {"youtube": {1: "yt"}, "staff": {2: "staff"}, "special": {3: "s"}}
        with (
            patch.object(ranktracker.RankTrackerCog, "do_watchlist", AsyncMock()),
            patch.object(ranktracker, "get_player_ranks", return_value=after),
            patch.object(
                subscriptions, "_current", subscriptions.Subscriptions(rank=channels)
            ),
            patch.object(cog, "update_stat_channels", new_callable=AsyncMock),
            support.fail_saves(cog.bot.database, OSError("disk full")),
        ):
            with self.assertRaises(OSError):
                await cog.poll()
            self.assertEqual(cog.data.to_dict(), before)
            self.assertEqual(support.queued_alerts(cog.bot.database), [])
            await cog.poll()
            await cog.poll()
        self.assertEqual(cog.data.to_dict(), after)
        alerts = support.queued_alerts(cog.bot.database)
        self.assertEqual(
            [(alert.channel_id, alert.content) for alert in alerts],
            [(1, "yt"), (2, "staff"), (2, "")],
        )
        self.assertEqual(
            [alert.embeds[0].get("title") for alert in alerts],
            [
                "After went from [YOUTUBE] to [ዞ] rank!",
                "After went from [YOUTUBE] to [ዞ] rank!",
                "Before changed their IGN to After",
            ],
        )

    async def test_unchanged_rank_lists_do_not_rewrite_the_state_file(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        ranks: dict[str, ranktracker.PlayerRank] = {
            "player": {"name": "Name", "rank": "youtube"}
        }
        cog.data.data = ranks
        cog.data.replace = AsyncMock(wraps=cog.data.replace)
        with (
            patch.object(ranktracker.RankTrackerCog, "do_watchlist", AsyncMock()),
            patch.object(
                ranktracker,
                "get_player_ranks",
                return_value={"player": {"name": "Name", "rank": "youtube"}},
            ),
            patch.object(cog, "update_stat_channels", new_callable=AsyncMock) as stats,
        ):
            await cog.poll()
        cog.data.replace.assert_not_awaited()
        stats.assert_awaited_once()
        self.assertEqual(cog.data.to_dict(), ranks)

    async def test_fire_sale_alert_build_failure_keeps_the_sale_for_retry(self) -> None:
        cog = firesaletracker.FireSaleTrackerCog(support.make_bot())
        cog.data.data = {"OLD": {"amount": 1}}
        sales = {"NEW": {"amount": 2}}
        with (
            patch.object(firesaletracker, "get_fire_sales", return_value=sales),
            patch.object(cog, "make_fire_sale_embed", return_value=Mock()),
            patch.object(firesaletracker, "send", side_effect=[OSError, []]) as send,
            patch.object(cog.uploads, "flush", new_callable=AsyncMock),
        ):
            with self.assertRaises(OSError):
                await cog.poll()
            self.assertNotIn("NEW", cog.data)
            await cog.poll()
        self.assertEqual(send.call_count, 2)
        self.assertEqual(cog.data["NEW"], sales["NEW"])

    async def test_failed_active_upload_does_not_skip_ended_uploads(self) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())
        with (
            patch.object(cog.active_uploads, "flush", side_effect=OSError),
            patch.object(cog.ended_uploads, "flush", new_callable=AsyncMock) as flush,
        ):
            with self.assertRaises(OSError):
                await cog.upload_queue()
        flush.assert_awaited_once()

    async def test_failed_active_close_does_not_skip_the_ended_collection(self) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())
        with (
            patch.object(cog.active_uploads, "close", side_effect=OSError),
            patch.object(cog.ended_uploads, "close", new_callable=AsyncMock) as close,
        ):
            with self.assertRaises(OSError):
                await cog.close_resources()
        close.assert_awaited_once()

    async def test_auction_failure_waits_for_other_tasks(self) -> None:
        completed = False

        async def fail() -> None:
            raise OSError("failed request")

        async def complete() -> None:
            nonlocal completed
            await asyncio.sleep(0)
            await asyncio.sleep(0)
            completed = True

        with self.assertRaises(OSError):
            await auctionhouse.finish_tasks(fail(), complete())
        self.assertTrue(completed)

    async def test_auction_poll_uploads_the_successful_scanner_after_a_failure(
        self,
    ) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())

        async def scan_ended() -> float:
            await asyncio.sleep(0)
            cog.ended_uploads.append({"_id": "ended"})
            return 30.0

        async def upload() -> None:
            self.assertEqual(cog.ended_uploads.docs, [{"_id": "ended"}])

        with (
            patch.object(
                cog, "active_scanner", new_callable=AsyncMock, side_effect=OSError
            ),
            patch.object(cog, "ended_scanner", side_effect=scan_ended),
            patch.object(cog, "upload_queue", side_effect=upload) as flush,
        ):
            with self.assertRaises(OSError):
                await cog.poll()
        flush.assert_awaited_once()

    async def test_first_fire_sale_poll_saves_without_notifications(self) -> None:
        cog = firesaletracker.FireSaleTrackerCog(support.make_bot())
        cog.initialized = False
        cog.data.data = {}
        cog.data.replace = AsyncMock(wraps=cog.data.replace)
        sales = {"ONE": {"amount": 1}, "TWO": {"amount": 2}}
        with (
            patch.object(
                firesaletracker,
                "get_fire_sales",
                new_callable=AsyncMock,
                return_value=sales,
            ),
            patch.object(firesaletracker, "send", return_value=[]) as send,
            patch.object(cog.uploads, "flush", new_callable=AsyncMock),
        ):
            await cog.poll()
        send.assert_not_called()
        cog.data.replace.assert_awaited_once()
        self.assertEqual(cog.data.to_dict(), sales)

    async def test_queue_keeps_records_added_during_upload(self) -> None:
        queue: list[Document] = [{"_id": "first"}]
        uploaded: list[Document] = []

        async def update(docs: list[Document]) -> None:
            uploaded.extend(docs)
            if docs[0]["_id"] == "first":
                queue.append({"_id": "second"})

        await flush_queue(Mock(update_many=AsyncMock(side_effect=update)), queue)
        self.assertEqual(uploaded, [{"_id": "first"}, {"_id": "second"}])
        self.assertEqual(queue, [])

    async def test_upload_drops_documents_that_cannot_be_encoded(self) -> None:
        queue: list[Document] = [
            {"_id": "good"},
            {"_id": "big", "n": 2**64},
            {"_id": "surrogate", "s": "\ud800"},
            {"_id": "last"},
        ]
        uploaded: list[Document] = []

        async def update(docs: list[Document]) -> None:
            for doc in docs:
                bson.encode(doc)
            uploaded.extend(docs)

        with self.assertLogs(mongo.logger, level="ERROR"):
            await flush_queue(Mock(update_many=AsyncMock(side_effect=update)), queue)
        self.assertEqual(uploaded, [{"_id": "good"}, {"_id": "last"}])
        self.assertEqual(queue, [])

    async def test_failed_upload_retains_the_queue(self) -> None:
        queue = [{"_id": "first"}]
        with self.assertRaises(OSError):
            await flush_queue(Mock(update_many=AsyncMock(side_effect=OSError)), queue)
        self.assertEqual(queue, [{"_id": "first"}])

    async def test_auction_fetch_rejects_a_malformed_response(self) -> None:
        with patch.object(
            auctionhouse.http,
            "get_json",
            new_callable=AsyncMock,
            return_value={"success": False},
        ):
            with self.assertRaises(ValueError):
                await auctionhouse.get_active_auctions()

    async def test_bad_auction_does_not_stop_the_batch(self) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())
        with (
            patch.object(
                cog,
                "on_auction",
                new_callable=AsyncMock,
                side_effect=[ValueError("bad item"), None],
            ) as process,
            self.assertLogs(auctionhouse.logger, level="ERROR"),
        ):
            await asyncio.gather(
                cog.process_auction({"uuid": "bad"}, {}),
                cog.process_auction({"uuid": "good"}, {}),
            )
        self.assertEqual(process.await_count, 2)

    async def test_failed_alert_does_not_repeat_the_scanned_auctions(self) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())
        cog.last_scanned_active = 1000
        auctions = [
            {"uuid": "a", "start": 1500, "item_bytes": ""},
            {"uuid": "b", "start": 1500, "item_bytes": ""},
        ]
        pages = [
            {"lastUpdated": 2000, "auctions": auctions},
            {"lastUpdated": 3000, "auctions": auctions},
        ]
        with (
            patch.object(auctionhouse, "get_active_auctions", side_effect=pages),
            patch.object(auctionhouse, "decode_single", return_value={}),
            patch.object(
                cog,
                "on_auction",
                new_callable=AsyncMock,
                side_effect=[RuntimeError("player lookup failed"), []],
            ) as process,
            self.assertLogs(auctionhouse.logger, level="ERROR"),
        ):
            await cog.active_scanner()
            await cog.active_scanner()
        self.assertEqual(process.await_count, 2)
        self.assertEqual(cog.last_scanned_active, 3000)

    async def test_upload_failure_keeps_the_scanner_schedule(self) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())
        with (
            patch.object(cog, "active_scanner", return_value=40.0),
            patch.object(cog, "ended_scanner", return_value=30.0),
            patch.object(cog, "upload_queue", side_effect=OSError),
            self.assertLogs(auctionhouse.logger, level="ERROR"),
        ):
            self.assertEqual(await cog.poll(), 30.0)

    async def test_late_auction_api_backs_off_until_it_updates(self) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())
        with patch.object(auctionhouse.time, "time", return_value=1000.0):
            self.assertEqual(cog.next_delay("active", 950_000, False), 10.0)
            delays = [cog.next_delay("active", 900_000, False) for _ in range(6)]
            self.assertEqual(delays, [1.0, 2.0, 4.0, 8.0, 16.0, 16.0])
            self.assertEqual(cog.next_delay("ended", 900_000, False), 1.0)
            self.assertEqual(cog.next_delay("active", 900_000, True), 1.0)

    async def test_rank_list_that_shrinks_by_half_needs_confirmation(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        before: dict[str, ranktracker.PlayerRank] = {
            str(i): {"name": f"P{i}", "rank": "youtube"} for i in range(6)
        }
        after: dict[str, ranktracker.PlayerRank] = {
            "0": {"name": "P0", "rank": "youtube"}
        }
        cog.data.data = before
        with (
            patch.object(ranktracker.RankTrackerCog, "do_watchlist", AsyncMock()),
            patch.object(ranktracker, "get_player_ranks", return_value=after),
            patch.object(ranktracker, "invalidate_rank_lists") as invalidate,
            patch.object(cog, "on_rank_remove", return_value=[]) as remove,
            self.assertLogs(ranktracker.logger, level="ERROR"),
        ):
            await cog.poll()
            await cog.poll()
            remove.assert_not_called()
            self.assertEqual(invalidate.call_count, 2)
            await cog.poll()
        self.assertEqual(remove.call_count, 5)
        self.assertEqual(cog.data.to_dict(), after)
        self.assertEqual(cog.shrunken_polls, 0)

    async def test_small_rank_changes_do_not_need_confirmation(self) -> None:
        before: dict[str, ranktracker.PlayerRank] = {
            str(i): {"name": f"P{i}", "rank": "youtube"} for i in range(6)
        }
        after = {key: value for key, value in before.items() if key != "0"}
        self.assertEqual(ranktracker.shrunken_ranks(before, after), [])
        self.assertEqual(
            ranktracker.shrunken_ranks({"a": {"name": "A", "rank": "mojang"}}, {}), []
        )


class JobTrackerTests(unittest.IsolatedAsyncioTestCase):
    def job(self, title: str) -> jobtracker.Job:
        return jobtracker.Job(title, 1, ["q"], None, ["o"])

    async def test_empty_job_list_needs_confirmation(self) -> None:
        cog = jobtracker.JobTrackerCog(support.make_bot())
        cog.data.data = {"Dev": self.job("Dev").to_dict()}
        with (
            patch.object(jobtracker, "get_jobs", return_value=[]),
            patch.object(cog, "on_job_update", return_value=[]) as notify,
            self.assertLogs(jobtracker.logger, level="WARNING"),
        ):
            await cog.poll()
            await cog.poll()
            notify.assert_not_called()
            await cog.poll()
        notify.assert_called_once()
        self.assertEqual(cog.data.to_dict(), {})

    async def test_first_run_saves_jobs_without_notifications(self) -> None:
        cog = jobtracker.JobTrackerCog(support.make_bot())
        cog.data.data = {}
        cog.initialized = False
        with (
            patch.object(jobtracker, "get_jobs", return_value=[self.job("Dev")]),
            patch.object(cog, "on_job_update", return_value=[]) as notify,
        ):
            await cog.poll()
        notify.assert_not_called()
        self.assertIn("1", cog.data)
        self.assertTrue(cog.initialized)

    async def test_jobs_with_the_same_title_are_tracked_apart(self) -> None:
        cog = jobtracker.JobTrackerCog(support.make_bot())
        first = jobtracker.Job("Dev", 1, ["q"], None, ["o"])
        second = jobtracker.Job("Dev", 2, ["q"], None, ["o"])
        # Older saved state is keyed by title.
        cog.data.data = {"Dev": first.to_dict()}
        cog.initialized = True
        with (
            patch.object(jobtracker, "get_jobs", return_value=[first, second]),
            patch.object(cog, "on_job_update", return_value=[]) as notify,
        ):
            await cog.poll()
        notify.assert_called_once_with(second, True)
        self.assertEqual(set(cog.data), {"1", "2"})
        with (
            patch.object(jobtracker, "get_jobs", return_value=[second]),
            patch.object(cog, "on_job_update", return_value=[]) as notify,
        ):
            await cog.poll()
        notify.assert_called_once()
        self.assertEqual(notify.call_args.args[0].listing_id, 1)
        self.assertFalse(notify.call_args.args[1])

    async def test_new_job_after_an_empty_saved_list_is_announced(self) -> None:
        cog = jobtracker.JobTrackerCog(support.make_bot())
        cog.data.data = {}
        cog.initialized = True
        with (
            patch.object(jobtracker, "get_jobs", return_value=[self.job("Dev")]),
            patch.object(cog, "on_job_update", return_value=[]) as notify,
        ):
            await cog.poll()
        notify.assert_called_once()

    async def test_invalid_rank_lookup_never_reaches_the_api(self) -> None:
        with patch.object(ranktracker.http, "get", new_callable=AsyncMock) as fetch:
            with self.assertRaises(ranktracker.mojang.PlayerNotFound):
                await ranktracker.get_rankname("../ranks")
        fetch.assert_not_awaited()

    async def test_full_watchlist_rejects_new_players(self) -> None:
        state: TrackerState[ranktracker.WatchEntry] = TrackerState(
            support.make_database(), "rankwatchlist"
        )
        # Only the entry count matters here.
        state.data = {"a": "rank"}
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.watch_list = state
        inter = support.make_inter()
        with (
            patch.object(ranktracker, "WATCH_LIST_LIMIT", 1),
            patch.object(
                ranktracker.mojang,
                "get",
                new_callable=AsyncMock,
                return_value=Mock(id="b", name="Player"),
            ),
        ):
            await cog.watch.callback(cog, inter, "Player")
        self.assertEqual(state.to_dict(), {"a": "rank"})
        self.assertEqual(support.error_title(inter), "Watchlist Full!")

    async def test_unwatch_during_a_rank_lookup_is_kept(self) -> None:
        state: TrackerState[ranktracker.WatchEntry] = TrackerState(
            support.make_database(), "rankwatchlist"
        )
        state.data = {"a": {"rankname": None, "name": "A", "added_by": 1}}
        cog = ranktracker.RankTrackerCog(support.make_bot())
        cog.watch_list = state

        async def lookup(_: str) -> str:
            # /ranks unwatch runs while the rank lookup waits on the network.
            await state.remove_and_save("a")
            return "[VIP] A"

        with patch.object(ranktracker, "get_rankname", side_effect=lookup):
            await cog.do_watchlist()
        self.assertEqual(state.to_dict(), {})

    async def test_auction_items_decode_off_the_event_loop(self) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())
        loop_thread = threading.get_ident()
        threads: list[int] = []

        def decode(item_bytes: object) -> Document:
            threads.append(threading.get_ident())
            return {}

        cog.last_scanned_ended = 1000
        auctions = [
            {"auction_id": "a", "item_bytes": "", "timestamp": 1500},
            {"auction_id": "b", "item_bytes": "", "timestamp": 1500},
        ]
        with (
            patch.object(
                auctionhouse,
                "get_ended_auctions",
                return_value={"lastUpdated": 2000, "auctions": auctions},
            ),
            patch.object(auctionhouse, "decode_single", side_effect=decode),
        ):
            await cog.ended_scanner()
        self.assertEqual(len(set(threads)), 1)
        self.assertNotEqual(threads[0], loop_thread)
        self.assertEqual([doc["_id"] for doc in cog.ended_uploads.docs], ["a", "b"])

    async def test_malformed_auction_items_are_skipped(self) -> None:
        cog = auctionhouse.AuctionTrackerCog(support.make_bot())
        with self.assertLogs(auctionhouse.logger, level="WARNING"):
            await cog.process_auction(
                {"uuid": "a"}, *auctionhouse.decode_items([{"uuid": "a"}])
            )
        self.assertEqual(cog.active_uploads.docs, [])

    async def test_leather_colors_use_the_low_24_bits(self) -> None:
        auction: auctionhouse.Auction = {
            "uuid": "a",
            "item_name": "Boots",
            "bin": True,
            "starting_bid": 1,
            "auctioneer": "b" * 32,
        }
        item: auctionhouse.Item = {
            "tag": {
                "display": {"color": 0x1123456},
                "ExtraAttributes": {"id": "TEST_HELMET"},
            }
        }
        player = Mock(name="Player", avatar="", id="b" * 32)
        with patch.object(auctionhouse.mojang, "get", return_value=player):
            embed = await auctionhouse.make_auction_embed(auction, item)
        assert embed.color is not None
        assert embed.thumbnail.url is not None
        self.assertEqual(embed.color.value, 0x123456)
        self.assertTrue(embed.thumbnail.url.endswith("/123456.png"))

    async def test_ended_fire_sales_are_forgotten_and_can_repeat(self) -> None:
        cog = firesaletracker.FireSaleTrackerCog(support.make_bot())
        cog.initialized = False
        cog.data.data = {"OLD": {"end": 1_000}, "LIVE": {"end": 10**15}}
        with (
            patch.object(firesaletracker, "get_fire_sales", return_value={}),
            patch.object(firesaletracker, "send", return_value=[]),
            patch.object(cog.uploads, "flush", new_callable=AsyncMock),
        ):
            await cog.poll()
            self.assertEqual(set(cog.data), {"LIVE"})
            cog.data.data = {}
            with patch.object(
                firesaletracker,
                "get_fire_sales",
                return_value={"OLD": {"end": 10**15}},
            ):
                with patch.object(cog, "make_fire_sale_embed") as make:
                    await cog.poll()
        make.assert_called_once()


class ServerStatusLookupTests(unittest.IsolatedAsyncioTestCase):
    async def test_motd_lookup_retries_transient_dns_and_socket_errors(self) -> None:
        server = Mock(
            async_status=AsyncMock(
                side_effect=[
                    OSError("Server did not respond with any information!"),
                    Mock(description="  Line 1  \n  Line 2  "),
                ]
            )
        )
        with (
            patch.object(
                minecraft.JavaServer,
                "async_lookup",
                new_callable=AsyncMock,
                side_effect=[LifetimeTimeout(timeout=10, errors=[]), server, server],
            ) as lookup,
            patch.object(minecraft.asyncio, "sleep", new_callable=AsyncMock) as sleep,
        ):
            motd = await motdtracker.get_motd()
        self.assertEqual(motd, ["Line 1", "Line 2"])
        self.assertEqual(lookup.await_count, 3)
        self.assertEqual([call.args[0] for call in sleep.await_args_list], [1, 2])
        assert lookup.await_args is not None
        self.assertEqual(
            lookup.await_args.kwargs, {"timeout": minecraft.LOOKUP_TIMEOUT}
        )

    async def test_motd_lookup_raises_after_exhausting_retries(self) -> None:
        with (
            patch.object(
                minecraft.JavaServer,
                "async_lookup",
                new_callable=AsyncMock,
                side_effect=LifetimeTimeout(timeout=10, errors=[]),
            ) as lookup,
            patch.object(
                motdtracker.http,
                "get_json",
                new_callable=AsyncMock,
                return_value={"online": False},
            ) as fallback,
            patch.object(minecraft.asyncio, "sleep", new_callable=AsyncMock),
        ):
            with self.assertRaises(LifetimeTimeout):
                await motdtracker.get_motd()
        self.assertEqual(lookup.await_count, minecraft.STATUS_ATTEMPTS)
        fallback.assert_awaited_once_with(motdtracker.MCSTATUS_API_URL)

    async def test_motd_lookup_falls_back_to_mcstatus_api_when_direct_fails(
        self,
    ) -> None:
        server = Mock(
            async_status=AsyncMock(
                side_effect=OSError("Server did not respond with any information!")
            )
        )
        with (
            patch.object(
                minecraft.JavaServer,
                "async_lookup",
                new_callable=AsyncMock,
                return_value=server,
            ) as lookup,
            patch.object(
                motdtracker.http,
                "get_json",
                new_callable=AsyncMock,
                return_value={
                    "online": True,
                    "motd": {"raw": "  Line 1  \n  Line 2  "},
                },
            ) as fallback,
            patch.object(minecraft.asyncio, "sleep", new_callable=AsyncMock),
        ):
            motd = await motdtracker.get_motd()
        self.assertEqual(motd, ["Line 1", "Line 2"])
        self.assertEqual(lookup.await_count, minecraft.STATUS_ATTEMPTS)
        fallback.assert_awaited_once_with(motdtracker.MCSTATUS_API_URL)

    async def test_motd_lookup_raises_direct_error_when_fallback_request_fails(
        self,
    ) -> None:
        server = Mock(
            async_status=AsyncMock(
                side_effect=OSError("Server did not respond with any information!")
            )
        )
        with (
            patch.object(
                minecraft.JavaServer,
                "async_lookup",
                new_callable=AsyncMock,
                return_value=server,
            ),
            patch.object(
                motdtracker.http,
                "get_json",
                new_callable=AsyncMock,
                side_effect=HTTPError("fallback failed"),
            ) as fallback,
            patch.object(minecraft.asyncio, "sleep", new_callable=AsyncMock),
        ):
            with self.assertRaises(OSError):
                await motdtracker.get_motd()
        fallback.assert_awaited_once_with(motdtracker.MCSTATUS_API_URL)

    async def test_alpha_lookup_retries_transient_errors(self) -> None:
        raw = {
            "version": {"name": "1.21", "protocol": 767},
            "players": {"max": 500},
            "description": "Alpha",
        }
        server = Mock(async_status=AsyncMock(return_value=Mock(raw=raw)))
        with (
            patch.object(
                minecraft.JavaServer,
                "async_lookup",
                new_callable=AsyncMock,
                side_effect=[LifetimeTimeout(timeout=10, errors=[]), server],
            ) as lookup,
            patch.object(minecraft.asyncio, "sleep", new_callable=AsyncMock),
        ):
            data = await alphatracker.get_alpha_data()
        self.assertEqual(data["MOTD"], "Alpha")
        self.assertEqual(lookup.await_count, 2)


class RankChangeAlertTests(unittest.IsolatedAsyncioTestCase):
    async def test_rank_change_sends_one_alert_to_both_ranks_channels(self) -> None:
        cog = ranktracker.RankTrackerCog(support.make_bot())
        channels = {"youtube": {1: "a", 2: "b"}, "staff": {2: "c", 3: "d"}}
        with patch.object(
            subscriptions, "_current", subscriptions.Subscriptions(rank=channels)
        ):
            alerts = cog.on_rank_change("uuid", "Name", "youtube", "staff")
        self.assertEqual(
            [(alert.channel_id, alert.content) for alert in alerts],
            [(1, "a"), (2, "c"), (3, "d")],
        )
        self.assertEqual(
            {alert.embeds[0].get("title") for alert in alerts},
            {"Name went from [YOUTUBE] to [ዞ] rank!"},
        )


class WatchlistCommandTests(unittest.IsolatedAsyncioTestCase):
    def cog(self, name: str) -> ranktracker.RankTrackerCog:
        cog = ranktracker.RankTrackerCog(
            support.make_bot(is_owner=AsyncMock(return_value=False))
        )
        cog.watch_list = TrackerState(support.make_database(), name)
        cog.watch_list.data = {"b": {"rankname": None, "name": "Player", "added_by": 1}}
        return cog

    async def unwatch(self, cog: ranktracker.RankTrackerCog, user_id: int) -> Mock:
        inter = support.make_inter(author=Mock(id=user_id))
        player = Mock(id="b")
        player.name = "Player"
        with patch.object(
            ranktracker.mojang, "get", new_callable=AsyncMock, return_value=player
        ):
            await cog.unwatch.callback(cog, inter, "Player")
        return inter

    async def test_only_the_user_who_added_a_player_can_remove_them(self) -> None:
        cog = self.cog("unwatch-other")
        inter = await self.unwatch(cog, 2)
        self.assertEqual(support.error_title(inter), "Not Your Player!")
        self.assertIn("b", cog.watch_list)
        inter = await self.unwatch(cog, 1)
        self.assertNotIn("b", cog.watch_list)
        self.assertEqual(
            inter.send.call_args.kwargs["embed"].title, "Removed From Watchlist"
        )

    async def test_unwatch_preserves_a_replacement_entry(self) -> None:
        cog = self.cog("unwatch-replaced")

        async def owner_check(_: object) -> bool:
            await cog.watch_list.set_and_save("b", {"name": "Player", "added_by": 3})
            return True

        with patch.object(cog.bot, "is_owner", side_effect=owner_check):
            inter = await self.unwatch(cog, 2)
        self.assertEqual(support.error_title(inter), "Watchlist Changed!")
        self.assertEqual(cog.watch_list["b"], {"name": "Player", "added_by": 3})

    async def test_first_scan_keeps_who_added_the_player(self) -> None:
        cog = self.cog("watch-scan")
        with patch.object(ranktracker, "get_rankname", return_value="§7Player"):
            await cog.do_watchlist()
        self.assertEqual(
            cog.watch_list["b"],
            {"rankname": "§7Player", "name": "Player", "added_by": 1},
        )


class StatusCountTests(unittest.IsolatedAsyncioTestCase):
    async def test_item_counts_are_reused_between_status_changes(self) -> None:
        item_db = Mock(count_documents=AsyncMock(return_value=1234))
        bot = Mock(
            change_presence=AsyncMock(),
            services=Mock(item_db=item_db),
        )
        cog = StatusUpdaterCog(bot)
        await cog._item_count_status("TEST_MEMENTO")
        await cog._item_count_status("TEST_MEMENTO")
        item_db.count_documents.assert_awaited_once()
        self.assertEqual(
            bot.change_presence.await_args.kwargs["activity"].state,
            "Tracking 1,234 Test Memento items",
        )
