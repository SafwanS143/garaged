#!/usr/bin/env python3
"""People who sign in to the garaged PWA: invite and list.

    python scripts/people.py add "Safwan" you@example.com --admin
    python scripts/people.py list

The app's Settings page does the same once there's an admin; this script is
for the first one. Cognito emails the person a temporary password. They sign
in at the app's address, choose their own password, then add a passkey.

Restrict, allow and remove are in the app (Settings > People).

Needs boto3 and an AWS login: aws sso login --profile garaged
"""

from __future__ import annotations

import argparse
import contextlib
import os
import re
import sys
from datetime import UTC, datetime

POOL_NAME = "garaged-family"
# The name becomes the command source "app (<name>)" (the Pi's rule).
NAME_RE = re.compile(r"[A-Za-z0-9 _.'-]{1,40}")


def session(args):
    try:
        import boto3  # imported here so --help works without it
    except ModuleNotFoundError:
        sys.exit(f"people.py needs boto3: {sys.executable} -m pip install boto3")
    return boto3.Session(profile_name=args.profile, region_name=args.region)


def pool_id(cognito) -> str:
    for page in cognito.get_paginator("list_user_pools").paginate(MaxResults=60):
        for pool in page["UserPools"]:
            if pool["Name"] == POOL_NAME:
                return pool["Id"]
    sys.exit(f"no user pool named {POOL_NAME}; run terraform apply in infra/main first")


def add(args) -> int:
    name = args.name.strip().replace("’", "'")
    if not NAME_RE.fullmatch(name):
        print("name: 1-40 letters, digits, spaces and _ . ' -", file=sys.stderr)
        return 2
    email = args.email.strip().lower()
    s = session(args)
    cognito = s.client("cognito-idp")
    pid = pool_id(cognito)
    people = s.resource("dynamodb").Table(args.table)
    # Someone removed, or an invite that failed half-way, still has an account
    # that can't sign in: start over with a new one (as the app does).
    if any(
        p.get("email", "").lower() == email and p.get("status") != "removed"
        for p in people.scan()["Items"]
    ):
        print(f"{email} already has access; see `people.py list`", file=sys.stderr)
        return 1
    with contextlib.suppress(cognito.exceptions.UserNotFoundException):
        cognito.admin_delete_user(UserPoolId=pid, Username=email)
    out = cognito.admin_create_user(
        UserPoolId=pid,
        Username=email,
        UserAttributes=[
            {"Name": "email", "Value": email},
            {"Name": "email_verified", "Value": "true"},
            {"Name": "name", "Value": name},
        ],
        DesiredDeliveryMediums=["EMAIL"],
    )
    user = out["User"]
    sub = next(a["Value"] for a in user["Attributes"] if a["Name"] == "sub")
    groups = ["garage-operators"] + (["garage-admins"] if args.admin else [])
    for g in groups:
        cognito.admin_add_user_to_group(UserPoolId=pid, Username=user["Username"], GroupName=g)
    people.put_item(
        Item={
            "sub": sub,
            "name": name,
            "email": email,
            "role": "admin" if args.admin else "family",
            "status": "active",
            "created_at": datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ"),
        }
    )
    print(f"Added {name} ({', '.join(groups)}). Cognito has emailed them a temporary password.")
    return 0


def list_people(args) -> int:
    items = session(args).resource("dynamodb").Table(args.table).scan()["Items"]
    if not items:
        print("no people")
        return 0
    for i in sorted(items, key=lambda i: i.get("created_at", "")):
        role, status = i.get("role", ""), i.get("status", "")
        print(f"{i['name']:<16} {role:<7} {status:<11} {i.get('email', '')}")
    return 0


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description="garaged people (PWA sign-in)")
    p.add_argument("--profile", default=os.environ.get("AWS_PROFILE", "garaged"))
    p.add_argument("--region", default="ca-central-1")
    p.add_argument("--table", default="garaged-people")
    sub = p.add_subparsers(dest="cmd", required=True)

    a = sub.add_parser("add", help="invite someone (Cognito emails a temporary password)")
    a.add_argument("name", help='shown in the app and the activity log, e.g. "Mom"')
    a.add_argument("email")
    a.add_argument("--admin", action="store_true", help="can manage voice keys and people")
    a.set_defaults(func=add)

    sub.add_parser("list", help="list people").set_defaults(func=list_people)

    args = p.parse_args(argv)
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
