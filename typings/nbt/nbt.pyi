# Type stub for the parts of the NBT library (github.com/RagingEnby/NBT) that
# Skypixel uses. The library ships no types.
from typing import IO

class MalformedFileError(Exception): ...

# The value a leaf tag holds after parsing.
type TagValue = int | float | str | bytearray | list[int] | None

class TAG:
    # Parsed tags always carry a name. A tag built in code can hold None, but
    # Skypixel only reads names from parsed data.
    name: str
    value: TagValue
    def __init__(self, value: TagValue = None, name: str | None = None) -> None: ...

class TAG_Int(TAG): ...

class TAG_String(TAG):
    def __init__(
        self,
        value: str | None = None,
        name: str | None = None,
        buffer: IO[bytes] | None = None,
    ) -> None: ...

class TAG_List(TAG):
    tags: list[TAG]
    def __init__(
        self,
        type: type[TAG] | None = None,
        value: TagValue = None,
        name: str | None = None,
        buffer: IO[bytes] | None = None,
    ) -> None: ...

class TAG_Compound(TAG):
    tags: list[TAG]
    def __init__(
        self, buffer: IO[bytes] | None = None, name: str | None = None
    ) -> None: ...

class NBTFile(TAG_Compound):
    def __init__(self, *, fileobj: IO[bytes] | None = None) -> None: ...
    def write_file(self, *, buffer: IO[bytes]) -> None: ...
