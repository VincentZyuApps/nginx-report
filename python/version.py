"""📦 版本信息：与 pyproject.toml 同步发布。"""

import importlib.metadata
import pathlib
import tomllib


def _read_version() -> str:
    try:
        return importlib.metadata.version("nginx-report-python")
    except importlib.metadata.PackageNotFoundError:
        cfg = pathlib.Path(__file__).with_name("pyproject.toml")
        return tomllib.loads(cfg.read_text(encoding="utf-8"))["project"]["version"]


VERSION = _read_version()
