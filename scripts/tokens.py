#!/usr/bin/env python3
"""Device tokens for the garaged API: mint, list, revoke.

    python scripts/tokens.py mint "Safwan's iPhone" --owner Safwan
    python scripts/tokens.py mint "Dad's iPhone" --owner Dad --scope close-only
    python scripts/tokens.py list
    python scripts/tokens.py revoke t-3f9a1c0b7e

A token is printed once, when it's minted. Only its SHA-256 hash is stored
(table garaged-tokens), so a lost token can't be recovered: revoke it and mint
a new one. Revoking takes effect on the next request.

(Not named token.py: that would hide Python's own `token` module.)

Needs boto3 and an AWS login: aws sso login --profile garaged
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import os
import re
import secrets
import sys
from datetime import UTC, datetime

PREFIX = "gdt_"
SCOPES = ("operate", "close-only")
# The device name becomes the command's source, "voice (<name>)", which the Pi
# limits to 64 characters of A-Z a-z 0-9 space _ . : ( ) ' -.
NAME_RE = re.compile(r"[A-Za-z0-9 _.'-]{1,40}")


def new_token() -> str:
    """gdt_ + 43 characters of base64url: 256 random bits."""
    raw = base64.urlsafe_b64encode(secrets.token_bytes(32)).rstrip(b"=").decode()
    return PREFIX + raw


def token_hash(token: str) -> str:
    return hashlib.sha256(token.encode()).hexdigest()


def table(args):
    try:
        import boto3  # imported here so --help works without it
    except ModuleNotFoundError:
        sys.exit(f"tokens.py needs boto3: {sys.executable} -m pip install boto3")

    session = boto3.Session(profile_name=args.profile, region_name=args.region)
    return session.resource("dynamodb").Table(args.table)


def now_iso() -> str:
    return datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def mint(args) -> int:
    name = args.name.strip()
    if not NAME_RE.fullmatch(name):
        print(
            "name: 1-40 characters of letters, digits, space and _ . ' - "
            "(type a straight apostrophe, not a curly one)",
            file=sys.stderr,
        )
        return 2
    token = new_token()
    h = token_hash(token)
    token_id = "t-" + h[:10]
    table(args).put_item(
        Item={
            "hash": h,
            "token_id": token_id,
            "name": name,
            "owner": args.owner or name,
            "scope": args.scope,
            "revoked": False,
            "created_at": now_iso(),
        },
        ConditionExpression="attribute_not_exists(#h)",
        ExpressionAttributeNames={"#h": "hash"},
    )
    print(f"Minted {token_id} for {name!r} (scope {args.scope}).")
    print("This is the only time the token is shown. Store it on the device now:\n")
    print(f"    {token}\n")
    print("Try it:")
    print(f'    curl -H "Authorization: Bearer {token}" <api_url>/status')
    return 0


def list_tokens(args) -> int:
    items, kwargs = [], {}
    tbl = table(args)
    while True:
        page = tbl.scan(**kwargs)
        items += page["Items"]
        if "LastEvaluatedKey" not in page:
            break
        kwargs["ExclusiveStartKey"] = page["LastEvaluatedKey"]
    if not items:
        print("no tokens")
        return 0
    items.sort(key=lambda i: i.get("created_at", ""))
    rows = [("ID", "NAME", "OWNER", "SCOPE", "CREATED", "LAST USED", "STATUS")]
    for i in items:
        status = "restricted" if i.get("restricted") else "active"
        if i.get("revoked"):
            status = "revoked " + i.get("revoked_at", "")[:10]
        rows.append(
            (
                i.get("token_id", "?"),
                i.get("name", ""),
                i.get("owner", ""),
                i.get("scope", ""),
                i.get("created_at", "")[:10],
                i.get("last_used_at", "never")[:16].replace("T", " "),
                status,
            )
        )
    widths = [max(len(r[c]) for r in rows) for c in range(len(rows[0]))]
    for r in rows:
        print("  ".join(cell.ljust(w) for cell, w in zip(r, widths, strict=True)).rstrip())
    return 0


def revoke(args) -> int:
    tbl = table(args)
    matches, kwargs = [], {}
    while True:
        page = tbl.scan(
            FilterExpression="token_id = :t",
            ExpressionAttributeValues={":t": args.token_id},
            **kwargs,
        )
        matches += page["Items"]
        if "LastEvaluatedKey" not in page:
            break
        kwargs["ExclusiveStartKey"] = page["LastEvaluatedKey"]
    if not matches:
        print(f"no token {args.token_id}; see `tokens.py list`", file=sys.stderr)
        return 1
    item = matches[0]
    if item.get("revoked"):
        print(f"{args.token_id} ({item.get('name')}) was already revoked")
        return 0
    tbl.update_item(
        Key={"hash": item["hash"]},
        UpdateExpression="SET revoked = :y, revoked_at = :t",
        ExpressionAttributeValues={":y": True, ":t": now_iso()},
    )
    print(f"revoked {args.token_id} ({item.get('name')})")
    return 0


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description="garaged device tokens")
    p.add_argument("--profile", default=os.environ.get("AWS_PROFILE", "garaged"))
    p.add_argument("--region", default="ca-central-1")
    p.add_argument("--table", default="garaged-tokens")
    sub = p.add_subparsers(dest="cmd", required=True)

    m = sub.add_parser("mint", help="make a token and print it once")
    m.add_argument("name", help='device name, e.g. "Safwan\'s iPhone"')
    m.add_argument("--owner", help="whose device (default: the name)")
    m.add_argument("--scope", choices=SCOPES, default="operate")
    m.set_defaults(func=mint)

    sub.add_parser("list", help="list tokens (never shows the secret)").set_defaults(
        func=list_tokens
    )

    r = sub.add_parser("revoke", help="revoke a token by its id")
    r.add_argument("token_id", help="t-..., from `list`")
    r.set_defaults(func=revoke)

    args = p.parse_args(argv)
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
