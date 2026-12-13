"""Configuration: one TOML file the owner edits. No command-line flag can widen it.

The path comes from CAREER_INTEL_CONFIG or $XDG_CONFIG_HOME/career-intel/config.toml. It is
deliberately not a CLI flag: an agent allowed to run `career-intel ...` by command prefix must
not be able to point the tool at a config of its own (new hosts, JobSpy on, another profile).
"""

from __future__ import annotations

import os
import tomllib
from dataclasses import dataclass, field
from pathlib import Path

from . import policy
from .errors import UsageError

DEFAULT_TARGET_ROLES: dict[str, list[str]] = {
    "llm-engineering": ["llm", "llms", "generative ai", "genai", "gen ai", "prompt engineer"],
    "rag": ["rag", "retrieval"],
    "llmops": [
        "llmops", "mlops", "ml platform", "ai platform", "ml infrastructure",
        "ai infrastructure", "ml infra", "ai infra",
    ],
    "ai-systems-engineering": [
        "ai systems", "ml systems", "agent", "agents", "agentic", "inference", "ai engineer",
    ],
    "ai-ml-engineering": [
        "machine learning engineer", "ml engineer", "ai ml", "applied ai", "applied ml",
        "ai researcher", "research engineer", "applied scientist",
    ],
}  # fmt: skip

DEFAULT_WEIGHTS = {"required": 3.0, "technology": 2.0, "nice_to_have": 1.0}
JOBSPY_ALLOWED_SITES = ("indeed", "glassdoor")
LINKEDIN_GUEST_DEFAULT_CAP = 20
LINKEDIN_GUEST_MAX_CAP = 50


@dataclass
class Board:
    ats: str
    org: str
    company: str | None = None
    store_all: bool = False


@dataclass
class Config:
    state_dir: Path
    context_path: Path
    career_subdir: str = "knowledge/career"
    # Evidence from notes with another visibility is withheld from group replies.
    share_visibility: tuple[str, ...] = ("public", "shareable")
    careers_hosts: tuple[str, ...] = ()
    min_interval_s: float = 1.0
    cache_ttl_s: int = 6 * 3600
    negative_ttl_s: int = 24 * 3600
    timeout_s: float = 20.0
    target_roles: dict[str, list[str]] = field(default_factory=lambda: dict(DEFAULT_TARGET_ROLES))
    weights: dict[str, float] = field(default_factory=lambda: dict(DEFAULT_WEIGHTS))
    boards: list[Board] = field(default_factory=list)
    jobspy_enabled: bool = False
    jobspy_sites: tuple[str, ...] = JOBSPY_ALLOWED_SITES
    jobspy_min_interval_s: float = 10.0
    jobspy_country: str = "brazil"
    # Logged-out reading of one LinkedIn job per link. Off unless the owner turns it on.
    linkedin_guest: bool = False
    linkedin_guest_daily_cap: int = LINKEDIN_GUEST_DEFAULT_CAP

    @property
    def db_path(self) -> Path:
        return self.state_dir / "career.db"


def _home() -> Path:
    return Path(os.environ.get("HOME") or Path.home())


def config_path() -> Path:
    explicit = os.environ.get("CAREER_INTEL_CONFIG")
    if explicit:
        return Path(explicit)
    base = os.environ.get("XDG_CONFIG_HOME") or str(_home() / ".config")
    return Path(base) / "career-intel" / "config.toml"


def _expand(value: str) -> Path:
    return Path(os.path.expandvars(value)).expanduser()


def load(path: Path | None = None) -> Config:
    path = path or config_path()
    data: dict = {}
    if path.exists():
        try:
            data = tomllib.loads(path.read_text(encoding="utf-8"))
        except (tomllib.TOMLDecodeError, OSError) as exc:
            raise UsageError("bad_config", detail={"path": str(path), "error": str(exc)}) from exc
    elif os.environ.get("CAREER_INTEL_CONFIG"):
        raise UsageError("bad_config", detail={"path": str(path), "error": "does not exist"})

    state_base = os.environ.get("XDG_STATE_HOME") or str(_home() / ".local" / "state")
    cfg = Config(
        state_dir=_expand(data.get("state_dir", str(Path(state_base) / "career-intel"))),
        context_path=_expand(
            data.get("profile", {}).get("context_path", "~/Projects/GitHub/v1cferr/context")
        ),
    )
    try:
        # A switch that accepts LinkedIn's terms must be an explicit boolean: `"false"` or
        # `1` is a mistake, not a yes.
        guest = data.get("linkedin_guest", False)
        cap = data.get("linkedin_guest_daily_cap", LINKEDIN_GUEST_DEFAULT_CAP)
        if not isinstance(guest, bool) or isinstance(cap, bool) or not isinstance(cap, int):
            raise ValueError("linkedin_guest must be true or false, its daily cap an integer")
        cfg.linkedin_guest = guest
        # The cap is not configurable past a ceiling: this source stays occasional.
        cfg.linkedin_guest_daily_cap = max(0, min(cap, LINKEDIN_GUEST_MAX_CAP))

        profile = data.get("profile", {})
        cfg.career_subdir = str(profile.get("career_subdir", cfg.career_subdir))
        cfg.share_visibility = tuple(profile.get("share_visibility", cfg.share_visibility))

        fetch = data.get("fetch", {})
        cfg.careers_hosts = tuple(str(h).strip().lower() for h in fetch.get("careers_hosts", ()))
        bad = [h for h in cfg.careers_hosts if not policy.valid_host_entry(h)]
        if bad:
            raise ValueError(f"careers_hosts entries refused: {bad}")
        # The floor is not configurable downwards: ~1 request per second per host.
        cfg.min_interval_s = max(1.0, float(fetch.get("min_interval_s", cfg.min_interval_s)))
        cfg.cache_ttl_s = int(fetch.get("cache_ttl_s", cfg.cache_ttl_s))
        cfg.negative_ttl_s = int(fetch.get("negative_ttl_s", cfg.negative_ttl_s))
        cfg.timeout_s = float(fetch.get("timeout_s", cfg.timeout_s))

        if "target_roles" in data:
            cfg.target_roles = {
                str(k): [str(x) for x in v] for k, v in data["target_roles"].items()
            }
        cfg.weights.update({k: float(v) for k, v in data.get("weights", {}).items()})
        cfg.boards = [
            Board(
                ats=str(b["ats"]).lower(),
                org=str(b["org"]),
                company=b.get("company"),
                store_all=bool(b.get("store_all", False)),
            )
            for b in data.get("boards", [])
        ]

        jobspy = data.get("jobspy", {})
        cfg.jobspy_enabled = bool(jobspy.get("enabled", False))
        cfg.jobspy_sites = tuple(str(s).lower() for s in jobspy.get("sites", cfg.jobspy_sites))
        cfg.jobspy_min_interval_s = max(5.0, float(jobspy.get("min_interval_s", 10.0)))
        cfg.jobspy_country = str(jobspy.get("country", cfg.jobspy_country))
    except (KeyError, TypeError, ValueError, AttributeError) as exc:
        raise UsageError("bad_config", detail={"path": str(path), "error": repr(exc)}) from exc
    return cfg
