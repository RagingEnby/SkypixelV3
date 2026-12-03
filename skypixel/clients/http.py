import asyncio
import logging
from collections.abc import Collection
from typing import TYPE_CHECKING, Literal, Unpack
from urllib.parse import urlsplit

import curl_cffi
from curl_cffi.const import CurlHttpVersion, CurlOpt
from curl_cffi.requests.exceptions import RequestException

from skypixel.domain.types import JSON
from skypixel.settings import load_api_url

if TYPE_CHECKING:
    from curl_cffi.requests.session import RequestParams

    class RequestOptions(RequestParams, total=False):
        attempts: int
        retry_statuses: Collection[int]


logger: logging.Logger = logging.getLogger(__name__)
SESSION: curl_cffi.AsyncSession[curl_cffi.Response] | None = None
CLOSED: bool = False
RETRY_STATUSES: set[int] = {429, 500, 502, 503, 504}
MAX_RETRY_AFTER: int = 30
# The bot runs on the same host as api.ragingenby.dev. Calling it directly
# skips Cloudflare, so its limits and bot checks never apply to the bot.
API_URL: str = load_api_url()
# The API rejects requests past 200 in flight across all clients.
API_CONCURRENCY: int = 16
_api_slots: asyncio.Semaphore = asyncio.Semaphore(API_CONCURRENCY)
# Cloudflare resets multiplexed HTTP/2 streams from these hosts, causing curl
# (55)/(56) errors on concurrent Hypixel polls. Other hosts keep HTTP/2.
HTTP1_HOSTS: frozenset[str] = frozenset({"api.hypixel.net"})


def is_api_url(url: str) -> bool:
    return url.startswith(API_URL + "/")


def safe_url(url: str) -> str:
    parsed = urlsplit(url)
    return f"{parsed.scheme}://{parsed.hostname}{parsed.path}"


async def close() -> None:
    global CLOSED, SESSION
    if CLOSED:
        return
    # Tests patch CLOSED and SESSION by name, so they keep their names.
    CLOSED = True  # pyright: ignore[reportConstantRedefinition]
    session, SESSION = SESSION, None  # pyright: ignore[reportConstantRedefinition]
    if session is not None:
        await session.close()


async def get_session() -> curl_cffi.AsyncSession[curl_cffi.Response]:
    global SESSION
    if CLOSED:
        raise RuntimeError("The HTTP client has shut down.")
    if SESSION is None:
        SESSION = curl_cffi.AsyncSession(  # pyright: ignore[reportConstantRedefinition]
            discard_cookies=True,
            timeout=(10, 30),
            curl_options={CurlOpt.SSL_EC_CURVES: "X25519MLKEM768:X25519:P-256:P-384"},
        )
    return SESSION


async def request(
    method: Literal["GET", "POST"],
    url: str,
    *,
    attempts: int | None = None,
    retry_statuses: Collection[int] = RETRY_STATUSES,
    **kwargs: Unpack[RequestParams],
) -> curl_cffi.Response:
    if attempts is None:
        attempts = 3 if method == "GET" else 1
    # Untyped callers can pass anything, so keep the runtime check.
    if not isinstance(attempts, int) or attempts < 1:  # pyright: ignore[reportUnnecessaryIsInstance]
        raise ValueError("The request attempt count must be a positive integer.")
    session = await get_session()
    api: bool = is_api_url(url)
    if urlsplit(url).hostname in HTTP1_HOSTS:
        kwargs.setdefault("http_version", CurlHttpVersion.V1_1)  # pyright: ignore[reportUnknownMemberType]
    for attempt in range(attempts):
        delay = min(2**attempt, 5)
        try:
            if api:
                async with _api_slots:
                    response = await session.request(method, url, **kwargs)  # pyright: ignore[reportUnknownMemberType]
            else:
                response = await session.request(method, url, **kwargs)  # pyright: ignore[reportUnknownMemberType]
        except RequestException as error:
            if attempt == attempts - 1:
                raise
            logger.warning(
                "HTTP %s %s failed with %s: %s. Retrying attempt %s.",
                method,
                safe_url(url),
                type(error).__name__,
                error,
                attempt + 2,
            )
        else:
            logger.info(
                "%s %s %s", method, safe_url(response.url), response.status_code
            )
            if (
                method != "GET"
                or response.status_code not in retry_statuses
                or attempt == attempts - 1
            ):
                return response
            retry_after = response.headers.get("Retry-After")
            if isinstance(retry_after, str) and retry_after.isdigit():
                delay = max(delay, min(int(retry_after), MAX_RETRY_AFTER))
        await asyncio.sleep(delay)
    raise RuntimeError("The HTTP request did not complete.")


async def get(url: str, **kwargs: Unpack[RequestOptions]) -> curl_cffi.Response:
    return await request("GET", url, **kwargs)


async def post(url: str, **kwargs: Unpack[RequestOptions]) -> curl_cffi.Response:
    return await request("POST", url, **kwargs)


def read_json(response: curl_cffi.Response) -> JSON:
    """Parse the response body. curl_cffi leaves the result of json() untyped."""
    return response.json()  # pyright: ignore[reportUnknownMemberType, reportUnknownVariableType]


async def get_json(url: str, **kwargs: Unpack[RequestOptions]) -> JSON:
    response = await get(url, **kwargs)
    response.raise_for_status()
    return read_json(response)
