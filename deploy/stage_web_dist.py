import hashlib
import hmac
import io
import re
import sys
import tarfile
from pathlib import Path


def stage(archive, expected, dest):
    limit = 128 * 1024 * 1024
    if not re.fullmatch(r"[0-9a-f]{64}", expected):
        raise ValueError("expected a lower-case SHA-256")
    with archive.open("rb") as source:
        content = source.read(limit + 1)
    if len(content) > limit or not hmac.compare_digest(hashlib.sha256(content).hexdigest(), expected):
        raise ValueError("Web tarball failed size or SHA-256 check")

    dest.mkdir()
    seen = set()
    size = 0
    with tarfile.open(fileobj=io.BytesIO(content), mode="r:gz") as tar:
        for entry in tar:
            parts = entry.name.split("/")
            if (
                parts[0] != "dist"
                or any(part in ("", ".", "..") or "\\" in part for part in parts)
                or not (entry.isdir() or entry.isfile())
                or (len(parts) == 1 and not entry.isdir())
                or entry.name in seen
            ):
                raise ValueError(f"invalid Web tar entry: {entry.name!r}")
            seen.add(entry.name)
            size += entry.size
            if len(seen) > 10_000 or size > limit:
                raise ValueError("expanded Web tarball exceeds limits")
            path = dest.joinpath(*parts[1:])
            if entry.isdir():
                path.mkdir(parents=True, exist_ok=True)
            else:
                path.parent.mkdir(parents=True, exist_ok=True)
                with path.open("xb") as out, tar.extractfile(entry) as payload:
                    while chunk := payload.read(1024 * 1024):
                        out.write(chunk)
    if not (dest / "index.html").is_file() or not (dest / "assets").is_dir():
        raise ValueError("Web tarball must contain dist/index.html and dist/assets/")


if __name__ == "__main__":
    try:
        stage(Path(sys.argv[1]), sys.argv[2], Path(sys.argv[3]))
    except (ValueError, OSError, tarfile.TarError) as error:
        raise SystemExit(str(error))
