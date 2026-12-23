"""scripts/tokens.py and people.py, with AWS played by a few fakes."""

from __future__ import annotations

import importlib.util
from pathlib import Path
from types import SimpleNamespace

import pytest

SCRIPTS = Path(__file__).parents[2] / "scripts"


def load(name: str):
    spec = importlib.util.spec_from_file_location(f"scripts_{name}", SCRIPTS / f"{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class Table:
    def __init__(self, *items: dict) -> None:
        self.items = list(items)

    def scan(self, **_):
        return {"Items": self.items}

    def put_item(self, Item, **_):  # noqa: N803 (boto3's name)
        self.items.append(Item)


def test_tokens_list_says_which_keys_are_paused(monkeypatch, capsys):
    tokens = load("tokens")
    table = Table(
        {"token_id": "t-1", "name": "on"},
        {"token_id": "t-2", "name": "paused", "restricted": True},
        {"token_id": "t-3", "name": "gone", "restricted": True, "revoked": True},
    )
    monkeypatch.setattr(tokens, "table", lambda args: table)
    assert tokens.main(["list"]) == 0
    status = {line.split()[0]: line.split()[-1] for line in capsys.readouterr().out.splitlines()}
    assert status == {"ID": "STATUS", "t-1": "active", "t-2": "restricted", "t-3": "revoked"}


class Cognito:
    class exceptions:  # noqa: N801
        class UserNotFoundException(Exception): ...

    def __init__(self, *emails: str) -> None:
        self.users, self.groups = set(emails), []

    def admin_delete_user(self, UserPoolId, Username):  # noqa: N803
        if Username not in self.users:
            raise self.exceptions.UserNotFoundException
        self.users.remove(Username)

    def admin_create_user(self, Username, **_):  # noqa: N803
        assert Username not in self.users, "UsernameExistsException"
        self.users.add(Username)
        return {"User": {"Username": Username, "Attributes": [{"Name": "sub", "Value": "sub-new"}]}}

    def admin_add_user_to_group(self, GroupName, **_):  # noqa: N803
        self.groups.append(GroupName)


@pytest.mark.parametrize(
    ("accounts", "rows", "added"),
    [
        ((), (), True),
        (("mom@example.com",), (), True),  # an invite that failed half-way
        (("mom@example.com",), ({"email": "mom@example.com", "status": "removed"},), True),
        (("mom@example.com",), ({"email": "Mom@example.com", "status": "active"},), False),
        (("mom@example.com",), ({"email": "mom@example.com", "status": "restricted"},), False),
    ],
)
def test_people_add(monkeypatch, accounts, rows, added):
    people = load("people")
    cognito, table = Cognito(*accounts), Table(*rows)
    session = SimpleNamespace(
        client=lambda _: cognito, resource=lambda _: SimpleNamespace(Table=lambda _: table)
    )
    monkeypatch.setattr(people, "session", lambda args: session)
    monkeypatch.setattr(people, "pool_id", lambda c: "pool")
    assert people.main(["add", "Mom", "Mom@example.com"]) == (0 if added else 1)
    assert (table.items[len(rows) :] != []) == added
    if added:
        assert table.items[-1]["sub"] == "sub-new" and cognito.groups == ["garage-operators"]
    else:
        assert cognito.users == set(accounts)
