from unittest.mock import MagicMock, patch

import whatsapp


def test_flow_kind_is_forwarded_to_bridge():
    response = MagicMock(status_code=200)
    response.json.return_value = {"ok": True}
    with patch.object(whatsapp.requests, "post", return_value=response) as post:
        ok, _ = whatsapp.send_interactive_reply(
            "558500000000", "flow", option_id="tok-1", params_json='{"rota":"r1"}'
        )
    assert ok
    body = post.call_args.kwargs["json"]
    assert body["kind"] == "flow"
    assert body["option_id"] == "tok-1"
    assert body["params_json"] == '{"rota":"r1"}'


def test_unknown_kind_is_rejected():
    ok, msg = whatsapp.send_interactive_reply("558500000000", "bogus")
    assert not ok
    assert "flow" in msg
