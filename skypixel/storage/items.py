from pymongo import AsyncMongoClient

from skypixel.domain.types import Document
from skypixel.storage.mongo import QUERY_TIME_LIMIT_MS, Collection


def soul_rank_pipeline(query: Document) -> list[Document]:
    pipeline: list[Document] = [
        {"$match": query},
        {
            "$addFields": {
                "cleaned_player_name": {
                    "$let": {
                        "vars": {
                            "parts": {
                                "$split": ["$extraAttributes.captured_player", "§"]
                            }
                        },
                        "in": {
                            "$reduce": {
                                "input": {
                                    "$slice": ["$$parts", 1, {"$size": "$$parts"}]
                                },
                                "initialValue": {"$arrayElemAt": ["$$parts", 0]},
                                "in": {
                                    "$concat": [
                                        "$$value",
                                        {
                                            "$substrCP": [
                                                "$$this",
                                                1,
                                                {
                                                    "$subtract": [
                                                        {"$strLenCP": "$$this"},
                                                        1,
                                                    ]
                                                },
                                            ]
                                        },
                                    ]
                                },
                            }
                        },
                    }
                }
            }
        },
        {
            "$addFields": {
                "captured_rank": {
                    "$let": {
                        "vars": {"words": {"$split": ["$cleaned_player_name", " "]}},
                        "in": {
                            "$cond": {
                                "if": {"$gte": [{"$size": "$$words"}, 2]},
                                "then": {"$arrayElemAt": ["$$words", 0]},
                                "else": "NON",
                            }
                        },
                    }
                }
            }
        },
        {"$group": {"_id": "$captured_rank", "count": {"$sum": 1}}},
        {"$group": {"_id": None, "ranks": {"$push": {"k": "$_id", "v": "$count"}}}},
        {"$replaceRoot": {"newRoot": {"$arrayToObject": "$ranks"}}},
    ]
    return pipeline


class ItemRepository(Collection):
    def __init__(self, client: AsyncMongoClient[Document]) -> None:
        super().__init__(client, "SkyBlock", "itemdb")

    async def search_souls(self, query: Document) -> dict[str, int]:
        """Count souls by captured rank. Build the query with search_souls_query."""
        cursor = await self.collection.aggregate(
            soul_rank_pipeline(query), maxTimeMS=QUERY_TIME_LIMIT_MS
        )
        results = await cursor.to_list(length=1)
        return results[0] if results else {}
