"""Posting sources. Each ATS module exposes board_url, job_url, parse_board and parse_job."""

from __future__ import annotations

from . import ashby, greenhouse, lever

ATS = {"greenhouse": greenhouse, "lever": lever, "ashby": ashby}
