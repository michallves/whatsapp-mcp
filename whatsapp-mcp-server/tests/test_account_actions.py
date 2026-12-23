import sqlite3

import pytest

import account_actions
import whatsapp


@pytest.fixture
def bridge(monkeypatch, tmp_path):
    db = tmp_path / "messages.db"
    with sqlite3.connect(db) as conn:
        conn.executescript(
            """CREATE TABLE polls (message_id TEXT, chat_jid TEXT, creator TEXT);
            CREATE TABLE wa_events (message_id TEXT, chat_jid TEXT, creator TEXT);
            CREATE TABLE messages (id TEXT, chat_jid TEXT, is_from_me BOOLEAN);
            INSERT INTO polls VALUES ('P1', '1@g.us', '77'), ('MINE', '55@s.whatsapp.net', '99');
            INSERT INTO wa_events VALUES ('E1', '1@g.us', '77');
            INSERT INTO messages VALUES ('P1', '1@g.us', 0), ('MINE', '55@s.whatsapp.net', 1);"""
        )
    monkeypatch.setattr(whatsapp, "MESSAGES_DB_PATH", str(db))
    calls = []

    def post(endpoint, payload, timeout=60):
        calls.append((endpoint, payload))
        return 200, {"success": True, "id": "V1"}

    monkeypatch.setattr(whatsapp, "_bridge_post_json", post)
    monkeypatch.setattr(
        account_actions,
        "_get",
        lambda endpoint, params: {"success": True, "options": [{"name": "Manda"}, {"name": "Ajustar"}]},
    )
    return calls


def test_vote_finds_chat_and_author(bridge):
    out = account_actions.vote_poll("P1", [" manda "])
    assert out["voted"] == ["Manda"]
    assert bridge == [
        (
            "vote-poll",
            {
                "recipient": "1@g.us",
                "message_id": "P1",
                "from_me": False,
                "sender_jid": "77",
                "options": ["Manda"],
            },
        )
    ]


def test_vote_on_own_poll_and_removal(bridge):
    account_actions.vote_poll("MINE", [])
    assert bridge[0][1]["from_me"] is True
    assert bridge[0][1]["options"] == []


def test_vote_refuses_unknown_poll_and_option(bridge):
    assert not account_actions.vote_poll("NOPE", ["Manda"])["success"]
    out = account_actions.vote_poll("P1", ["Talvez"])
    assert "Manda, Ajustar" in out["message"]
    assert bridge == []


def test_respond_event(bridge):
    assert not account_actions.respond_event("E1", "sim")["success"]
    account_actions.respond_event("E1", "maybe", 2)
    assert bridge[0][0] == "respond-event"
    assert bridge[0][1]["response"] == "maybe"
    assert bridge[0][1]["extra_guests"] == 2


def test_buttons_use_the_label_as_id(bridge):
    account_actions.send_buttons("55", " Entrega? ", ["Sim", " ", "Não"])
    assert bridge[0][1]["buttons"] == [{"id": "Sim", "text": "Sim"}, {"id": "Não", "text": "Não"}]


def test_order_pix_total(bridge):
    items = [{"name": "Caneca", "quantity": 2, "price": 19.9}, {"name": "Entrega", "price": 5}]
    account_actions.send_order_pix("55", "Pedido", items, "a@b.com", "EMAIL", "Loja", "Fortaleza", "PED1")
    assert bridge[0][1]["total_cents"] == 4480
    assert not account_actions.send_order_pix("55", "x", [], "k", "EVP", "L", "F", "1")["success"]


def test_labels_and_chat_state_validation(bridge):
    assert not account_actions.set_chat_label("55")["success"]
    assert not account_actions.set_chat_state("55", "delete")["success"]
    account_actions.set_chat_state("55", "mute", 8)
    assert bridge == [("chat-state", {"recipient": "55", "action": "mute", "mute_hours": 8})]


def test_buttons_with_photo(bridge):
    account_actions.send_buttons("55", "Buquê", ["Eu quero esse"], media_path="/out/a.jpg")
    assert bridge[0][1]["media_path"] == "/out/a.jpg"


def test_cards_get_one_id_per_card(bridge):
    card = {"media_path": "/out/a.jpg", "text": "Buquê", "buttons": ["Eu quero esse"]}
    account_actions.send_cards("55", "Olha", [card, card])
    endpoint, payload = bridge[0]
    assert endpoint == "send-carousel"
    assert [c["buttons"][0]["id"] for c in payload["cards"]] == ["1:Eu quero esse", "2:Eu quero esse"]


def test_cards_refuse_what_cannot_be_drawn(bridge):
    card = {"media_path": "/out/a.jpg", "text": "Buquê", "buttons": ["Quero"]}
    assert not account_actions.send_cards("55", "Olha", [card])["success"]
    assert not account_actions.send_cards("55", "Olha", [card, {**card, "media_path": ""}])["success"]
    assert bridge == []


def test_catalog_link_keeps_only_digits(bridge):
    account_actions.send_catalog_link("55", "+55 (85) 99999-0000", title="Loja")
    assert bridge[0][1]["phone"] == "5585999990000"
    assert not account_actions.send_catalog_link("55", "")["success"]
