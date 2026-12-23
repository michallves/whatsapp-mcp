import functools
import os
import signal
import sys
import tempfile
from typing import Annotated, Any

import anyio
import requests
from mcp.server.fastmcp import FastMCP, Image
from pydantic import Field

import account_actions
import media_preview
import rich_messages
import transcription
import video
from mcp_config import resolve_host, resolve_port, resolve_transport
from parent_watchdog import install_stdio_parent_watchdog
from whatsapp import (
    MESSAGES_DB_PATH,
    msg_to_dict,
)
from whatsapp import (
    _fetch_image_url as whatsapp_fetch_image_url,
)
from whatsapp import (
    add_contact as whatsapp_add_contact,
)
from whatsapp import (
    delete_message as whatsapp_delete_message,
)
from whatsapp import (
    download_media as whatsapp_download_media,
)
from whatsapp import (
    edit_message as whatsapp_edit_message,
)
from whatsapp import (
    get_chat as whatsapp_get_chat,
)
from whatsapp import (
    get_contact_chats as whatsapp_get_contact_chats,
)
from whatsapp import (
    get_direct_chat_by_contact as whatsapp_get_direct_chat_by_contact,
)
from whatsapp import (
    get_group_profile_pictures as whatsapp_get_group_profile_pictures,
)
from whatsapp import (
    get_last_interaction as whatsapp_get_last_interaction,
)
from whatsapp import (
    get_message_context as whatsapp_get_message_context,
)
from whatsapp import (
    get_profile_picture as whatsapp_get_profile_picture,
)
from whatsapp import (
    get_sender_name as whatsapp_get_sender_name,
)
from whatsapp import (
    group_manage as whatsapp_group_manage,
)
from whatsapp import (
    list_chats as whatsapp_list_chats,
)
from whatsapp import (
    list_contact_aliases as whatsapp_list_contact_aliases,
)
from whatsapp import (
    list_messages as whatsapp_list_messages,
)
from whatsapp import (
    mark_messages_read as whatsapp_mark_messages_read,
)
from whatsapp import (
    open_flow as whatsapp_open_flow,
)
from whatsapp import (
    search_contacts as whatsapp_search_contacts,
)
from whatsapp import (
    send_audio_message as whatsapp_audio_voice_message,
)
from whatsapp import (
    send_file as whatsapp_send_file,
)
from whatsapp import (
    send_interactive_reply as whatsapp_send_interactive_reply,
)
from whatsapp import (
    send_message as whatsapp_send_message,
)
from whatsapp import (
    send_reaction as whatsapp_send_reaction,
)
from whatsapp import (
    set_contact_alias as whatsapp_set_contact_alias,
)
from whatsapp import (
    stage_image_bytes as whatsapp_stage_image_bytes,
)
from whatsapp import (
    submit_flow as whatsapp_submit_flow,
)

# Initialize FastMCP server. Env-var handling is deferred to the __main__ block
# so importing this module never parses env vars or exits the process.
mcp = FastMCP("whatsapp")


def threaded_tool():
    def register(fn):
        @functools.wraps(fn)
        async def run(*args, **kwargs):
            return await anyio.to_thread.run_sync(functools.partial(fn, *args, **kwargs))

        mcp.add_tool(run)
        return fn

    return register


PreviewDimension = Annotated[
    int,
    Field(
        strict=True,
        ge=media_preview.MIN_MAX_DIMENSION,
        le=media_preview.MAX_MAX_DIMENSION,
        description="Longest preview edge in pixels; must be an integer from 1 to 2048.",
    ),
]


@mcp.tool()
def search_contacts(query: str) -> list[dict[str, Any]]:
    """Search WhatsApp contacts by name or phone number.

    Args:
        query: Search term to match against contact names or phone numbers
    """
    contacts = whatsapp_search_contacts(query)
    return contacts


@mcp.tool()
def get_contact(
    identifier: str | None = None,
    phone_number: str | None = None,
    phone: str | None = None,
) -> dict[str, Any]:
    """Look up a WhatsApp contact by phone number, LID, or full JID.

    Automatically detects the identifier type and queries appropriately.

    Args:
        identifier: Phone number, LID, or full JID. Examples:
                    - "12025551234" (phone number)
                    - "35047067385985" (LID - numeric)
                    - "12025551234@s.whatsapp.net" (phone JID)
                    - "184125298348272@lid" (LID JID)
        phone_number: Backward-compatible alias for `identifier`.
        phone: Backward-compatible alias for `identifier` (matches README parameter name).

    Returns:
        Dictionary with jid, name, display_name, is_lid, and resolved status
    """
    if identifier is None:
        identifier = phone_number
    if identifier is None:
        identifier = phone
    if identifier is None:
        raise ValueError("Missing required argument: identifier (or phone_number / phone)")

    identifier = identifier.strip()
    if not identifier:
        raise ValueError("identifier must be non-empty")

    # Detect identifier type and normalize to JID.
    bare_numeric_digits: str | None = None
    if "@" in identifier:
        # Already a JID - use as-is
        jid = identifier
        is_lid = jid.endswith("@lid") or jid.split("@", 1)[-1] == "lid"
    else:
        digits = "".join(c for c in identifier if c.isdigit())
        if digits:
            # LIDs can overlap phone-number lengths, so bare numeric inputs try phone first.
            jid = f"{digits}@s.whatsapp.net"
            is_lid = False
            if identifier.isdigit():
                bare_numeric_digits = digits
        else:
            # Non-numeric and not a JID; try as-is.
            jid = identifier
            is_lid = False

    jid_user = jid.split("@", 1)[0]

    display_name: str | None = None
    resolved = False

    # Prefer chats table lookup via get_chat (works for both phone and LID contacts).
    candidates: list[tuple[str, bool]] = [(jid, is_lid)]
    if bare_numeric_digits:
        candidates.append((f"{bare_numeric_digits}@lid", True))

    chat = None
    for candidate_jid, candidate_is_lid in candidates:
        chat = whatsapp_get_chat(candidate_jid, include_last_message=False)
        if chat:
            jid = candidate_jid
            is_lid = candidate_is_lid
            jid_user = jid.split("@", 1)[0]
            break

    if chat and chat.get("name"):
        display_name = chat["name"]
        resolved = display_name not in (jid, jid_user)
    else:
        # Fallback: best-effort sender-name resolution (may use fuzzy LIKE lookup).
        display_name = whatsapp_get_sender_name(jid)
        resolved = display_name not in (jid, jid_user, identifier)

    return {
        "identifier": identifier,
        "jid": jid,
        "phone_number": jid_user if not is_lid else None,
        "lid": jid_user if is_lid else None,
        "name": display_name if resolved else jid_user,
        "display_name": display_name,
        "is_lid": is_lid,
        "resolved": resolved,
    }


@mcp.tool()
def list_messages(
    after: str | None = None,
    before: str | None = None,
    sender_phone_number: str | None = None,
    chat_jid: str | None = None,
    query: str | None = None,
    limit: int = 50,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1,
    sort_by: str = "newest",
) -> list[dict[str, Any]]:
    """Get WhatsApp messages matching specified criteria with optional context.

    Each message includes sender_display showing "Name (phone)" for easy identification.

    Args:
        after: ISO-8601 date string (e.g., "2026-01-01" or "2026-01-01T09:00:00")
        before: ISO-8601 date string (e.g., "2026-01-09" or "2026-01-09T18:00:00")
        sender_phone_number: Phone number to filter by sender (e.g., "12025551234")
        chat_jid: Chat JID to filter by (e.g., "12025551234@s.whatsapp.net" or group JID)
        query: Search term to filter messages by content
        limit: Max messages to return (default 50, max 500)
        page: Page number for pagination (default 0)
        include_context: Include surrounding messages for context (default True)
        context_before: Messages to include before each match (default 1)
        context_after: Messages to include after each match (default 1)
        sort_by: "newest" (default, most recent first) or "oldest" (chronological)
    """
    # Cap limit at 500 to prevent excessive queries
    limit = min(limit, 500)
    messages = whatsapp_list_messages(
        after=after,
        before=before,
        sender_phone_number=sender_phone_number,
        chat_jid=chat_jid,
        query=query,
        limit=limit,
        page=page,
        include_context=include_context,
        context_before=context_before,
        context_after=context_after,
        sort_by=sort_by,
    )
    return messages


@mcp.tool()
def list_chats(
    query: str | None = None,
    limit: int = 50,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active",
) -> list[dict[str, Any]]:
    """Get WhatsApp chats matching specified criteria.

    Args:
        query: Search term to filter chats by name or JID
        limit: Max chats to return (default 50, max 200)
        page: Page number for pagination (default 0)
        include_last_message: Include the last message in each chat (default True)
        sort_by: "last_active" (default, most recent first) or "name" (alphabetical)

    Returns:
        Chat dictionaries with jid, name, is_group, last_message_time, last_message,
        last_sender, last_is_from_me, last_read_time and unread. `last_read_time` is
        how far the chat has been read on any device (null if never reported); `unread`
        is true when the last message is inbound and newer than that marker, so chats
        already read on the phone are not reported as unread.
    """
    # Cap limit at 200 to prevent excessive queries
    limit = min(limit, 200)
    chats = whatsapp_list_chats(
        query=query, limit=limit, page=page, include_last_message=include_last_message, sort_by=sort_by
    )
    return chats


@mcp.tool()
def get_chat(chat_jid: str, include_last_message: bool = True) -> dict[str, Any]:
    """Get WhatsApp chat metadata by JID.

    Args:
        chat_jid: The JID of the chat to retrieve
        include_last_message: Whether to include the last message (default True)

    Returns:
        Chat dictionary — same shape as list_chats, including last_read_time and unread.
    """
    chat = whatsapp_get_chat(chat_jid, include_last_message)
    return chat


@mcp.tool()
def get_direct_chat_by_contact(sender_phone_number: str) -> dict[str, Any]:
    """Get WhatsApp chat metadata by sender phone number.

    Args:
        sender_phone_number: The phone number to search for
    """
    chat = whatsapp_get_direct_chat_by_contact(sender_phone_number)
    return chat


@mcp.tool()
def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> list[dict[str, Any]]:
    """Get all WhatsApp chats involving the contact.

    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    chats = whatsapp_get_contact_chats(jid, limit, page)
    return chats


@mcp.tool()
def get_last_interaction(jid: str) -> dict[str, Any]:
    """Get most recent WhatsApp message involving the contact.

    Args:
        jid: The JID of the contact to search for

    Returns:
        Message dictionary with id, timestamp, sender, content, etc. or empty dict if not found.
    """
    message = whatsapp_get_last_interaction(jid)
    return message if message else {}


@mcp.tool()
def get_message_context(message_id: str, before: int = 5, after: int = 5) -> dict[str, Any]:
    """Get context around a specific WhatsApp message.

    Args:
        message_id: The ID of the message to get context for
        before: Number of messages to include before the target message (default 5)
        after: Number of messages to include after the target message (default 5)
    """
    context = whatsapp_get_message_context(message_id, before, after)
    return {
        "message": msg_to_dict(context.message),
        "before": [msg_to_dict(message) for message in context.before],
        "after": [msg_to_dict(message) for message in context.after],
    }


@mcp.tool()
def send_message(
    recipient: str,
    message: str,
    quoted_message_id: str = "",
    quoted_sender_jid: str = "",
    quoted_content: str = "",
    mentions: list[str] | None = None,
) -> dict[str, Any]:
    """Send a WhatsApp message to a person or group. For group chats use the JID.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        message: The message text to send
        quoted_message_id: ID of the message to reply to (optional). When set, the sent
                           message will appear as a quoted reply in WhatsApp.
        quoted_sender_jid: Full JID of the author of the quoted message. Required for
                           group replies so WhatsApp renders the correct attribution.
        quoted_content: Text content of the quoted message, used for the reply preview.
                        Only plain text is supported; media previews are not included.
        mentions: Users to @-mention, as phone numbers with country code but no + (e.g.
                  ["420601234567"]) or JIDs. For each entry the message text must contain
                  a matching "@<number>" token (e.g. "hi @420601234567"), otherwise the
                  mention won't render on recipients' devices. Only meaningful in groups.

    Returns:
        A dictionary containing success status and a status message
    """
    # Validate input
    if not recipient:
        return {"success": False, "message": "Recipient must be provided"}

    # Call the whatsapp_send_message function with the unified recipient parameter
    success, status_message = whatsapp_send_message(
        recipient, message, quoted_message_id, quoted_sender_jid, quoted_content, mentions
    )
    return {"success": success, "message": status_message}


@mcp.tool()
def send_reaction(
    recipient: str,
    message_id: str,
    emoji: str,
    from_me: bool = False,
    sender_jid: str = "",
) -> dict[str, Any]:
    """Send (or remove) a reaction to a WhatsApp message.

    Args:
        recipient: The chat JID the message belongs to (e.g., "12025551234@s.whatsapp.net"
                   or a group JID like "123456789@g.us")
        message_id: The ID of the message to react to
        emoji: The reaction emoji (e.g., "👍"). Pass an empty string to remove the reaction.
        from_me: Whether the original message was sent by the current user (default False)
        sender_jid: JID of the original message sender — required for group messages when
                    from_me is False so the bridge can build the correct WhatsApp key

    Returns:
        A dictionary containing success status and a status message
    """
    success, status_message = whatsapp_send_reaction(recipient, message_id, emoji, from_me, sender_jid)
    return {"success": success, "message": status_message}


@mcp.tool()
def delete_message(recipient: str, message_id: str, sender_jid: str = "") -> dict[str, Any]:
    """Delete a WhatsApp message for everyone (revoke). Irreversible.

    Args:
        recipient: Chat JID the message belongs to
        message_id: ID of the message to delete
        sender_jid: Leave empty for messages sent by the current user. Only set it to revoke
                    someone else's message in a group where the current user is admin.
    """
    success, status_message = whatsapp_delete_message(recipient, message_id, sender_jid)
    return {"success": success, "message": status_message}


@mcp.tool()
def edit_message(recipient: str, message_id: str, text: str) -> dict[str, Any]:
    """Edit the text of a message sent by the current user (WhatsApp allows it for about 15 minutes after sending; text messages only).

    Args:
        recipient: Chat JID the message belongs to
        message_id: ID of the message to edit
        text: The new full text of the message
    """
    success, status_message = whatsapp_edit_message(recipient, message_id, text)
    return {"success": success, "message": status_message}


@mcp.tool()
def send_poll(
    recipient: str,
    question: str,
    options: list[str],
    allow_multiple: bool = False,
    hide_voter_names: bool = False,
    end_time: str = "",
    allow_add_option: bool = False,
) -> dict[str, Any]:
    """Create a WhatsApp poll (enquete) in a chat or group, with the same options as the app.

    Args:
        recipient: Phone number with country code (no +) or a JID (person or group@g.us)
        question: The poll question
        options: 2 to 12 distinct answer options
        allow_multiple: "Permitir várias respostas". False = each person picks one option
        hide_voter_names: "Ocultar nomes dos votantes" (anonymous votes)
        end_time: "Definir prazo": when voting closes, ISO 8601 like "2026-12-20T18:00"
                  (no offset = WHATSAPP_TIMEZONE or the server time) or unix seconds. Empty = no deadline
        allow_add_option: Let participants add their own options

    Returns:
        {success, message, id}. Keep the id to read the votes with get_poll_results.
    """
    return rich_messages.send_poll(
        recipient, question, options, allow_multiple, hide_voter_names, end_time, allow_add_option
    )


@mcp.tool()
def get_poll_results(message_id: str) -> dict[str, Any]:
    """Read the votes of a poll: each option with its vote count and who voted.

    Works for polls sent by this account and polls received in any chat while the bridge
    was running with poll support. A person who changes the vote counts only with the latest.

    Args:
        message_id: ID of the poll message (from send_poll or list_messages)
    """
    return rich_messages.poll_results(message_id)


@mcp.tool()
def vote_poll(message_id: str, options: list[str], chat_jid: str = "") -> dict[str, Any]:
    """Vote on a WhatsApp poll (enquete) as this account, in any chat or group.

    The vote replaces the previous one of this account. An empty list removes the vote.
    Read the options first with get_poll_results.

    Args:
        message_id: ID of the poll message (from list_messages or send_poll)
        options: Names of every option chosen; more than one only when the poll accepts it
        chat_jid: Chat of the poll; empty = the chat where it was stored
    """
    return account_actions.vote_poll(message_id, options, chat_jid)


@mcp.tool()
def respond_event(message_id: str, response: str, extra_guests: int = 0, chat_jid: str = "") -> dict[str, Any]:
    """Answer a WhatsApp event invitation as this account.

    Args:
        message_id: ID of the event message (from list_messages or send_event)
        response: going, not_going or maybe
        extra_guests: How many people come along, when the event allows it
        chat_jid: Chat of the event; empty = the chat where it was stored
    """
    return account_actions.respond_event(message_id, response, extra_guests, chat_jid)


@mcp.tool()
def send_buttons(
    recipient: str, text: str, buttons: list[str], footer: str = "", media_path: str = ""
) -> dict[str, Any]:
    """Send a message with quick reply buttons, optionally with a photo on top. The tap comes back as a normal reply.

    Unofficial on linked devices: more than 3 buttons may not be drawn by every WhatsApp version.

    Args:
        recipient: Phone number with country code (no +) or a JID
        text: The message
        buttons: 1 to 10 short labels (up to 20 characters); prefer up to 3
        footer: Optional small text under the message
        media_path: Optional photo (absolute path inside the outbox)
    """
    return account_actions.send_buttons(recipient, text, buttons, footer, media_path)


@mcp.tool()
def send_cards(recipient: str, text: str, cards: list[dict[str, Any]]) -> dict[str, Any]:
    """Send 2 to 10 swipeable cards, each with a photo, a short text and its own buttons.

    Args:
        recipient: Phone number with country code (no +) or a JID
        text: The message above the cards
        cards: Each one {"media_path": photo inside the outbox, "text": up to 160 characters, "buttons": [labels]};
            every card needs the same number of buttons (1 to 3)
    """
    return account_actions.send_cards(recipient, text, cards)


@mcp.tool()
def send_catalog_link(
    recipient: str, phone: str, text: str = "", title: str = "", description: str = "", media_path: str = ""
) -> dict[str, Any]:
    """Send the catalog card of a WhatsApp Business account.

    Args:
        recipient: Phone number with country code (no +) or a JID
        phone: Number of the business that owns the catalog, with country code
        text: Optional message before the link
        title: Optional card title
        description: Optional card description
        media_path: Optional card photo (absolute path inside the outbox)
    """
    return account_actions.send_catalog_link(recipient, phone, text, title, description, media_path)


@mcp.tool()
def send_location(
    recipient: str, latitude: float, longitude: float, name: str = "", address: str = ""
) -> dict[str, Any]:
    """Send a native location card with a map pin.

    Args:
        recipient: Phone number with country code (no +) or a JID
        latitude: Decimal degrees, like -3.7319
        longitude: Decimal degrees, like -38.5267
        name: Optional place name
        address: Optional address line
    """
    return account_actions.send_location(recipient, latitude, longitude, name, address)


@mcp.tool()
def send_order_pix(
    recipient: str,
    text: str,
    items: list[dict[str, Any]],
    key: str,
    key_type: str,
    merchant_name: str,
    city: str,
    reference: str,
) -> dict[str, Any]:
    """Send a Pix charge with the order summary: items, total and a button that copies the code with the amount.

    Args:
        recipient: Phone number with country code (no +) or a JID (person)
        text: Message shown on the card, like "Pedido 123"
        items: List of {name, quantity, price}; price is the unit price in reais
        key: The Pix key of who receives
        key_type: CPF, CNPJ, EMAIL, PHONE or EVP (random key)
        merchant_name: Name of who receives
        city: City of who receives
        reference: Order identifier, 1 to 25 letters or digits
    """
    return account_actions.send_order_pix(recipient, text, items, key, key_type, merchant_name, city, reference)


@mcp.tool()
def list_labels() -> dict[str, Any]:
    """List the chat labels (etiquetas) of a WhatsApp Business account."""
    return account_actions.list_labels()


@mcp.tool()
def set_chat_label(recipient: str, label: str = "", remove: list[str] | None = None) -> dict[str, Any]:
    """Add a label (etiqueta) to a chat and/or remove others. WhatsApp Business accounts only.

    Args:
        recipient: Phone number or JID of the chat
        label: Label to add; it is created when it does not exist
        remove: Names of the labels to take off
    """
    return account_actions.set_chat_label(recipient, label, remove)


@mcp.tool()
def set_chat_state(recipient: str, action: str, mute_hours: int = 0) -> dict[str, Any]:
    """Archive, pin or mute a chat of this account, or undo it.

    Args:
        recipient: Phone number or JID of the chat
        action: archive, unarchive, pin, unpin, mute or unmute
        mute_hours: For mute: 8, 168 (a week)...; 0 = always
    """
    return account_actions.set_chat_state(recipient, action, mute_hours)


@mcp.tool()
def send_contact(recipient: str, contacts: list[dict[str, str]]) -> dict[str, Any]:
    """Share one or more contact cards (vCard), like the Contact option in WhatsApp.

    Args:
        recipient: Phone number with country code (no +) or a JID (person or group@g.us)
        contacts: List of {"name": ..., "phone": ...} with optional "organization" and "email".
                  The phone needs the country code (e.g. "5585999990000").
    """
    return rich_messages.send_contacts(recipient, contacts)


@mcp.tool()
def send_sticker(
    recipient: str,
    media_path: str | None = None,
    image_base64: str | None = None,
    image_url: str | None = None,
) -> dict[str, Any]:
    """Send an image or short animation as a WhatsApp sticker (figurinha).

    The bridge converts it to a 512x512 WebP sticker, keeping transparency and padding the
    image to a square. A gif, mp4, webm or mov becomes an animated sticker (first 6 seconds).
    Pass exactly one source.

    Args:
        recipient: Phone number with country code (no +) or a JID (person or group@g.us)
        media_path: Path on the machine running this server (png, jpeg, webp, gif, mp4, webm or mov, up to 15 MB)
        image_base64: Image bytes, base64-encoded (png, jpeg, webp or gif)
        image_url: Public https URL of a png, jpeg, webp or gif (up to 5 MB)
    """
    return rich_messages.send_sticker(recipient, media_path, image_base64, image_url)


@mcp.tool()
def send_event(
    recipient: str,
    name: str,
    start_time: str,
    end_time: str = "",
    description: str = "",
    location_name: str = "",
    location_address: str = "",
    latitude: float | None = None,
    longitude: float | None = None,
    join_link: str = "",
    allow_extra_guests: bool = False,
    call_type: str = "",
    schedule_call: bool = False,
    reminder_minutes: int = 0,
) -> dict[str, Any]:
    """Create a WhatsApp event (Evento) that people can answer with Going / Maybe / Not going.

    Same fields as the event form in the app: name, description, start, optional end,
    optional place, optional WhatsApp call link (voice or video), +1 guests and reminder.

    Args:
        recipient: Group JID (id@g.us) or a person (phone with country code or JID)
        name: Event title
        start_time: ISO 8601 like "2026-12-20T19:30" (no offset = WHATSAPP_TIMEZONE or the server time)
                    or unix seconds
        end_time: Optional end, same format
        description: Optional details
        location_name: Optional place name
        location_address: Optional address
        latitude: Optional latitude of the place (with longitude)
        longitude: Optional longitude of the place
        join_link: Optional link of an existing call or meeting. A WhatsApp call link
                   (https://call.whatsapp.com/...) becomes the event's call button; any other
                   link (Meet, Zoom...) is added to the description, since the event card only
                   accepts WhatsApp call links
        allow_extra_guests: "Permitir acompanhantes": people can say they bring extra guests
        call_type: "voice" or "video" creates a new WhatsApp call link for the event
                   (the "Link de chamada do WhatsApp" option). Ignored when join_link is given
        schedule_call: Send it as a scheduled call ("Agendar ligação") instead of a regular event;
                       needs call_type or join_link
        reminder_minutes: Remind participants this many minutes before the start (0 = no reminder)

    Returns:
        {success, message, id}. Keep the id to read the answers with get_event_responses.
    """
    return rich_messages.send_event(
        recipient,
        name,
        start_time,
        end_time,
        description,
        location_name,
        location_address,
        latitude,
        longitude,
        join_link,
        allow_extra_guests,
        call_type,
        schedule_call,
        reminder_minutes,
    )


@mcp.tool()
def get_event_responses(message_id: str) -> dict[str, Any]:
    """Read who answered an event: going, maybe and not_going, plus extra guests.

    Args:
        message_id: ID of the event message (from send_event or list_messages)
    """
    return rich_messages.event_responses(message_id)


@mcp.tool()
def send_pix(
    recipient: str,
    key: str,
    key_type: str,
    merchant_name: str,
    amount: float | None = None,
    description: str = "",
    city: str = "",
    txid: str = "",
    mode: str = "card",
) -> dict[str, Any]:
    """Send a Pix payment request: the key, the receiver and, optionally, the amount.

    mode:
      - "card": the WhatsApp Pix card with the "Copiar chave Pix" button (default)
      - "text": a plain text message with the key and, when city is given, the
                "Pix copia e cola" code (works on every WhatsApp version)
      - "both": the card followed by the copia e cola code in a separate message

    Args:
        recipient: Phone number with country code (no +) or a JID (person or group@g.us)
        key: The Pix key (CPF, CNPJ, e-mail, phone as +5585..., or random key)
        key_type: CPF, CNPJ, EMAIL, PHONE or EVP (random key)
        merchant_name: Name of who receives the money
        amount: Optional amount in reais (e.g. 19.90)
        description: Optional text such as "Pedido 123"
        city: City of who receives; required to build the copia e cola code
        txid: Optional identifier written into the copia e cola code (letters and digits, up to 25)
        mode: card, text or both

    Returns:
        {success, message, id, ids, br_code}. br_code is the copia e cola code when city was given.
    """
    return rich_messages.send_pix(recipient, key, key_type, merchant_name, amount, description, city, txid, mode)


@mcp.tool()
def reply_to_interactive(
    recipient: str,
    kind: str,
    option_id: str = "",
    title: str = "",
    message_id: str = "",
    sender_jid: str = "",
    index: int = 0,
    name: str = "",
    params_json: str = "",
) -> dict[str, Any]:
    """Answer an interactive message (buttons, lists, quick replies, templates).

    Interactive messages are shown in list_messages with markers such as
    "[Botão id=abc] Sim" or "- [id=row1] Opção". Use those ids here.

    Args:
        recipient: Chat JID of the conversation
        kind: "button" (legacy buttons), "list" (list row), "template" (template quick
              reply), "native_flow" (quick_reply / list from native-flow messages; most
              modern business bots) or "flow" (submit a WhatsApp Flow form)
        option_id: The id shown in the marker of the chosen option; for kind="flow", the
                   flow_token shown in the "[Flow N]" marker
        title: The visible text of the chosen option
        message_id: ID of the interactive message being answered (recommended)
        sender_jid: JID of that message's sender (needed in groups)
        index: Button index, only for kind="template"
        name: native_flow only; response name (default "quick_reply")
        params_json: native_flow: raw response params, overrides the default
                     {"display_text","id"} payload. flow: JSON object with the form fields
                     to submit (the flow_token is added from option_id).

    WhatsApp Flows ("[Flow N]" markers): use open_flow and submit_flow, which open the
    form and fill it screen by screen. kind="flow" sends raw fields without checking them.
    """
    success, status_message = whatsapp_send_interactive_reply(
        recipient, kind, option_id, title, message_id, sender_jid, index, name, params_json
    )
    return {"success": success, "message": status_message}


@mcp.tool()
def open_flow(
    recipient: str,
    flow_id: str,
    flow_token: str,
    screen: str = "",
    data: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Open a WhatsApp Flow form (the "CLIQUE AQUI" button of a "[Flow N]" message).

    Does what tapping the button does on the phone: downloads the form, and shows
    the screen with its texts, the fields to fill (name, type, label, required,
    options with ids) and the button. Nothing is sent to the chat.

    Args:
        recipient: Chat JID of the business
        flow_id: flow_id from the "[Flow N]" marker
        flow_token: flow_token from the "[Flow N]" marker
        screen: "tela=" from the marker; empty lets the business choose the first screen
        data: "dados=" from the marker (JSON object); values shown as "<omitido...>" can be left out

    Returns {"screen": {...}, "data": {...}}. Answer it with submit_flow.
    """
    ok, result = whatsapp_open_flow(recipient, flow_id, flow_token, screen, data)
    return {"success": ok, **result}


@mcp.tool()
def submit_flow(
    recipient: str,
    flow_id: str,
    flow_token: str,
    screen: str,
    form: dict[str, Any] | None = None,
    data: dict[str, Any] | None = None,
    message_id: str = "",
    sender_jid: str = "",
) -> dict[str, Any]:
    """Fill the current screen of a WhatsApp Flow and press its button.

    Use the field names from open_flow (or from the previous submit_flow) as keys of
    form; for options use the option id, for multi-select (ChipsSelector, CheckboxGroup)
    a list of ids, for dates "YYYY-MM-DD".

    The result is either the next screen ({"screen", "data"}: call submit_flow again with
    that screen and pass that data back) or {"completed": true}, when the form was sent to
    the chat like the phone does. "error_message" means the business rejected the input:
    fix it and submit the same screen again.

    Args:
        recipient: Chat JID of the business
        flow_id: flow_id from the "[Flow N]" marker
        flow_token: flow_token from the "[Flow N]" marker
        screen: id of the screen being answered
        form: field values for this screen
        data: the "data" returned with this screen by open_flow/submit_flow
        message_id: ID of the "[Flow N]" message (quoted in the final answer)
        sender_jid: sender of that message (needed in groups)
    """
    ok, result = whatsapp_submit_flow(recipient, flow_id, flow_token, screen, form, data, message_id, sender_jid)
    return {"success": ok, **result}


@mcp.tool()
def mark_messages_read(
    message_ids: list[str],
    chat_jid: str,
    sender_jid: str = "",
    timestamp: str | None = None,
) -> dict[str, Any]:
    """Mark selected WhatsApp messages as read and send read receipts.

    This is an explicit external side effect. All message IDs must belong to the
    same chat and sender.

    Args:
        message_ids: IDs of the messages to mark as read
        chat_jid: JID of the chat containing the messages
        sender_jid: JID or bare phone number of the original sender; required for groups
        timestamp: Optional RFC 3339 read timestamp; defaults to the current time

    Returns:
        A dictionary containing success status and a status message
    """
    success, status_message = whatsapp_mark_messages_read(message_ids, chat_jid, sender_jid, timestamp)
    return {"success": success, "message": status_message}


@mcp.tool()
def send_file(recipient: str, media_path: str, caption: str = "") -> dict[str, Any]:
    """Send a file (image, video, document) via WhatsApp, optionally with a caption.

    When `caption` is provided, the file and text arrive as a single
    attachment-with-caption message (one bubble in the WA UI), instead of
    needing a separate follow-up send_message call. For group chats use the JID.

    Args:
        recipient: Either a phone number with country code (no + or symbols),
                 or a JID (e.g., "123456789@s.whatsapp.net" or "123456789@g.us")
        media_path: Absolute path to the media file (image, video, document)
        caption: Optional text rendered with the file as a caption. Omit for a
                 bare attachment.

    Returns:
        A dictionary containing success status and a status message
    """

    # Call the whatsapp_send_file function
    success, status_message = whatsapp_send_file(recipient, media_path, caption)
    return {"success": success, "message": status_message}


@mcp.tool()
def send_audio_message(recipient: str, media_path: str) -> dict[str, Any]:
    """Send any audio file as a WhatsApp audio message to the specified recipient. For group messages use the JID. If it errors due to ffmpeg not being installed, use send_file instead.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        media_path: The absolute path to the audio file to send (will be converted to Opus .ogg if it's not a .ogg file)

    Returns:
        A dictionary containing success status and a status message
    """
    success, status_message = whatsapp_audio_voice_message(recipient, media_path)
    return {"success": success, "message": status_message}


@mcp.tool()
def set_contact_alias(jid: str, alias: str) -> dict[str, Any]:
    """Set the display name the MCP shows for a contact, e.g. "Manoel Lopes - ALMA LABS - Coord".

    The alias is kept only by the MCP (contact_aliases.json next to messages.db). It does
    not change the phone's address book. It is used by search_contacts, list_chats and
    message senders, and searching also matches alias text such as the project or role.
    An empty alias removes it.

    Args:
        jid: Contact JID (number@s.whatsapp.net or number@lid) or phone number
        alias: Name to show; empty to remove the alias
    """
    return whatsapp_set_contact_alias(jid, alias)


@mcp.tool()
def add_contact(
    name: str | None = None,
    phone: str | None = None,
    message_id: str | None = None,
    chat_jid: str | None = None,
) -> dict[str, Any]:
    """Save a contact in the phone's address book (it syncs to the phone's default contacts account).

    Two ways to call it:
    - By number: pass phone and name. Numbers without a country code get the default one (55).
    - By contact card: pass message_id and chat_jid of a received contact card (vCard). name is
      optional and only allowed when the card holds a single number.

    Every number is checked on WhatsApp first; numbers that are not on WhatsApp are reported in
    "failed". Saved contacts also get a local alias so search_contacts finds them right away.

    Args:
        name: Full name to save (required with phone)
        phone: Phone number, e.g. "+55 85 99999-0000" or "85999990000"
        message_id: ID of the message that holds the contact card
        chat_jid: JID of the chat that holds that message
    """
    return whatsapp_add_contact(name=name, phone=phone, message_id=message_id, chat_jid=chat_jid)


@mcp.tool()
def list_contact_aliases() -> dict[str, str]:
    """List every contact alias as {phone number: display name}."""
    return whatsapp_list_contact_aliases()


# --- Groups and communities -------------------------------------------------
# Every tool below goes through POST /api/group-manage on the bridge. Creating
# groups, adding people and changing settings notifies the members: only do it
# when the user asked for that exact change.


@mcp.tool()
def list_groups() -> dict[str, Any]:
    """List every group and community this account is in (name, JID, is_community, parent)."""
    return whatsapp_group_manage("list_groups")


@mcp.tool()
def get_group_info(group_jid: str) -> dict[str, Any]:
    """Get a group or community: name, description, settings, owner, parent community and members (with admin flag).

    Args:
        group_jid: Group JID (id@g.us)
    """
    return whatsapp_group_manage("info", group_jid=group_jid)


@mcp.tool()
def create_group(
    name: str,
    participants: list[str],
    description: str | None = None,
    community_jid: str | None = None,
    announce_only: bool | None = None,
    admins_edit_info_only: bool | None = None,
    require_join_approval: bool | None = None,
) -> dict[str, Any]:
    """Create a WhatsApp group. Members are notified, so only do it when the user asked.

    Args:
        name: Group name, at most 25 characters
        participants: Phone numbers (5585999990000) or JIDs to add; you are added automatically.
            WhatsApp refuses some (privacy settings, not a contact): those come back in "results"
            or "group.participant_errors" with the error code
        description: Optional group description
        community_jid: Optional community JID (id@g.us); creates the group inside that community
        announce_only: Only admins can send messages
        admins_edit_info_only: Only admins can edit the group info
        require_join_approval: New members need admin approval
    """
    return whatsapp_group_manage(
        "create_group",
        name=name,
        participants=participants,
        description=description,
        parent_jid=community_jid,
        announce=announce_only,
        locked=admins_edit_info_only,
        join_approval=require_join_approval,
    )


@mcp.tool()
def create_community(
    name: str, description: str | None = None, participants: list[str] | None = None
) -> dict[str, Any]:
    """Create a WhatsApp community. WhatsApp also creates its announcement group automatically.

    Add existing groups with community_link_group, or new ones with create_group(community_jid=...).

    Args:
        name: Community name, at most 25 characters
        description: Optional description
        participants: Optional phone numbers or JIDs to add as members
    """
    return whatsapp_group_manage(
        "create_community", name=name, description=description, participants=participants or []
    )


@mcp.tool()
def community_link_group(community_jid: str, group_jid: str) -> dict[str, Any]:
    """Add an existing group to a community (you must be admin of both).

    Args:
        community_jid: Community JID (id@g.us)
        group_jid: Group to add (id@g.us)
    """
    return whatsapp_group_manage("link_group", parent_jid=community_jid, child_jid=group_jid)


@mcp.tool()
def community_unlink_group(community_jid: str, group_jid: str) -> dict[str, Any]:
    """Remove a group from a community. The group itself stays; it just stops being part of it.

    Args:
        community_jid: Community JID (id@g.us)
        group_jid: Group to remove (id@g.us)
    """
    return whatsapp_group_manage("unlink_group", parent_jid=community_jid, child_jid=group_jid)


@mcp.tool()
def list_community_groups(community_jid: str) -> dict[str, Any]:
    """List the groups that belong to a community (the announcement group is flagged).

    Args:
        community_jid: Community JID (id@g.us)
    """
    return whatsapp_group_manage("subgroups", group_jid=community_jid)


@mcp.tool()
def add_group_participants(group_jid: str, participants: list[str]) -> dict[str, Any]:
    """Add people to a group or community. Needs admin, and notifies them.

    Args:
        group_jid: Group JID (id@g.us)
        participants: Phone numbers or JIDs. Refusals are listed in "results" with WhatsApp's error code
    """
    return whatsapp_group_manage("add_participants", group_jid=group_jid, participants=participants)


@mcp.tool()
def remove_group_participants(group_jid: str, participants: list[str]) -> dict[str, Any]:
    """Remove people from a group or community. Needs admin.

    Args:
        group_jid: Group JID (id@g.us)
        participants: Phone numbers or JIDs to remove
    """
    return whatsapp_group_manage("remove_participants", group_jid=group_jid, participants=participants)


@mcp.tool()
def set_group_admins(group_jid: str, participants: list[str], admin: bool = True) -> dict[str, Any]:
    """Promote members to admin, or demote them back to regular members.

    Args:
        group_jid: Group JID (id@g.us)
        participants: Phone numbers or JIDs
        admin: True promotes to admin, False demotes
    """
    return whatsapp_group_manage("promote" if admin else "demote", group_jid=group_jid, participants=participants)


@mcp.tool()
def rename_group(group_jid: str, name: str) -> dict[str, Any]:
    """Rename a group or community (at most 25 characters).

    Args:
        group_jid: Group JID (id@g.us)
        name: New name
    """
    return whatsapp_group_manage("rename", group_jid=group_jid, name=name)


@mcp.tool()
def set_group_description(group_jid: str, description: str) -> dict[str, Any]:
    """Set the description of a group or community. An empty string removes it.

    Args:
        group_jid: Group JID (id@g.us)
        description: New description, at most 2048 characters
    """
    return whatsapp_group_manage("set_description", group_jid=group_jid, description=description)


@mcp.tool()
def set_group_photo(
    group_jid: str,
    image_path: str | None = None,
    image_base64: str | None = None,
    image_url: str | None = None,
) -> dict[str, Any]:
    """Set the photo of a group or community. Pass exactly one image source; none removes the photo.

    This server runs on its own machine (not the caller's). Only that machine can read image_path;
    a path from your own computer (e.g. C:\\Users\\...) fails with "File not found". From a remote
    client send the image itself: image_base64 (png, jpeg or webp, up to 5 MB) or image_url (public
    https link; the server downloads it, up to 3 redirects, every hop must stay https and public).
    The image is center-cropped to a square and resized to 640x640 JPEG.

    Args:
        group_jid: Group JID (id@g.us)
        image_path: Path on the machine running this server (not your own computer)
        image_base64: The image file's bytes, base64-encoded (png, jpeg or webp, up to 5 MB)
        image_url: Public https URL of the image
    """
    sources = [x for x in (image_path, image_base64, image_url) if x]
    if len(sources) > 1:
        return {"success": False, "message": "Pass only one of image_path, image_base64, image_url"}
    staged = image_path or None
    try:
        if image_base64:
            import base64
            import binascii

            raw = image_base64.split(",", 1)[1] if image_base64.startswith("data:") else image_base64
            try:
                data = base64.b64decode(raw, validate=False)
            except binascii.Error as e:
                return {"success": False, "message": f"image_base64 is not valid base64: {e}"}
            staged = whatsapp_stage_image_bytes(data)
        elif image_url:
            staged = whatsapp_stage_image_bytes(whatsapp_fetch_image_url(image_url))
    except (ValueError, requests.RequestException, OSError) as e:
        return {"success": False, "message": f"Could not get the image: {e}"}
    try:
        return whatsapp_group_manage("set_photo", group_jid=group_jid, media_path=staged)
    finally:
        if staged and staged != image_path:
            try:
                os.remove(staged)
            except OSError:
                pass


@mcp.tool()
def set_group_settings(
    group_jid: str,
    announce_only: bool | None = None,
    admins_edit_info_only: bool | None = None,
    require_join_approval: bool | None = None,
    who_can_add_members: str | None = None,
) -> dict[str, Any]:
    """Change group settings; only the ones you pass are changed.

    Args:
        group_jid: Group JID (id@g.us)
        announce_only: True = only admins can send messages
        admins_edit_info_only: True = only admins can edit name, photo and description
        require_join_approval: True = new members need admin approval
        who_can_add_members: "admin" or "all"
    """
    done: list[dict[str, Any]] = []
    steps: list[tuple[str, dict[str, Any]]] = []
    if announce_only is not None:
        steps.append(("set_announce", {"value": announce_only}))
    if admins_edit_info_only is not None:
        steps.append(("set_locked", {"value": admins_edit_info_only}))
    if require_join_approval is not None:
        steps.append(("set_join_approval", {"value": require_join_approval}))
    if who_can_add_members is not None:
        steps.append(("set_member_add_mode", {"mode": who_can_add_members}))
    if not steps:
        return {"success": False, "message": "No setting was given"}
    for action, extra in steps:
        result = whatsapp_group_manage(action, group_jid=group_jid, **extra)
        done.append({"action": action, "success": result.get("success", False), "message": result.get("message")})
        if not result.get("success"):
            break
    return {"success": all(d["success"] for d in done) and len(done) == len(steps), "steps": done}


@mcp.tool()
def get_group_invite_link(group_jid: str, reset: bool = False) -> dict[str, Any]:
    """Get the invite link of a group. reset=True revokes the old link and creates a new one.

    Args:
        group_jid: Group JID (id@g.us)
        reset: Revoke the current link first (anyone holding the old one loses access)
    """
    return whatsapp_group_manage("invite_link", group_jid=group_jid, reset=reset)


@mcp.tool()
def list_group_join_requests(group_jid: str) -> dict[str, Any]:
    """List people waiting for approval to join a group (groups with join approval on).

    Args:
        group_jid: Group JID (id@g.us)
    """
    return whatsapp_group_manage("list_requests", group_jid=group_jid)


@mcp.tool()
def answer_group_join_requests(group_jid: str, participants: list[str], approve: bool = True) -> dict[str, Any]:
    """Approve or reject pending join requests.

    Args:
        group_jid: Group JID (id@g.us)
        participants: JIDs from list_group_join_requests
        approve: True approves, False rejects
    """
    return whatsapp_group_manage(
        "approve_requests" if approve else "reject_requests", group_jid=group_jid, participants=participants
    )


@mcp.tool()
def preview_group_invite(invite_link: str) -> dict[str, Any]:
    """Read a group's name and size from an invite link without joining.

    Args:
        invite_link: https://chat.whatsapp.com/CODE or just the code
    """
    return whatsapp_group_manage("preview_link", code=invite_link)


@mcp.tool()
def join_group(invite_link: str) -> dict[str, Any]:
    """Join a group through an invite link. Only when the user asked to join that group.

    Args:
        invite_link: https://chat.whatsapp.com/CODE or just the code
    """
    return whatsapp_group_manage("join_link", code=invite_link)


@mcp.tool()
def leave_group(group_jid: str) -> dict[str, Any]:
    """Leave a group or community. Hard to undo (needs a new invite), so only on explicit request.

    Args:
        group_jid: Group JID (id@g.us)
    """
    return whatsapp_group_manage("leave", group_jid=group_jid)


@mcp.tool()
def get_profile_picture(jid: str, preview: bool = False, save_to: str | None = None) -> dict[str, Any]:
    """Download the profile picture of a WhatsApp contact or group.

    Args:
        jid: Contact JID (number@s.whatsapp.net or number@lid) or group JID (id@g.us)
        preview: Fetch the small thumbnail instead of the full-size image
        save_to: Optional destination path ON THE MACHINE RUNNING THIS SERVER (e.g. ~/deck/foto.jpg); a Windows path from the caller's computer is refused. Omit it to just get file_path in the bridge store

    Returns:
        success, status (ok, no_picture, private, rate_limited, not_connected, invalid_jid, error),
        a message and, on success, the local file_path. Contacts can hide their photo
        (status "private") or have none (status "no_picture").
    """
    return whatsapp_get_profile_picture(jid, preview, save_to)


@mcp.tool()
def get_group_profile_pictures(group_jid: str, dest_dir: str | None = None, preview: bool = False) -> dict[str, Any]:
    """Download the profile picture of every member of a WhatsApp group.

    Args:
        group_jid: Group JID (id@g.us)
        dest_dir: Optional directory ON THE MACHINE RUNNING THIS SERVER to copy the pictures to, named <name-slug>.jpg (a Windows path from the caller's computer is refused)
        preview: Fetch small thumbnails instead of full-size images

    Returns:
        group_name, counts and one entry per member with name, jid, phone_jid, status
        (ok, no_picture, private, rate_limited, ...) and file_path, so members without a
        photo are easy to spot.
    """
    return whatsapp_get_group_profile_pictures(group_jid, dest_dir, preview)


@threaded_tool()
def download_media(message_id: str, chat_jid: str) -> dict[str, Any]:
    """Download media from a WhatsApp message and get the local file path.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message

    Returns:
        A dictionary containing success status, a status message, and the file path if successful
    """
    file_path = whatsapp_download_media(message_id, chat_jid)

    if file_path:
        return {"success": True, "message": "Media downloaded successfully", "file_path": file_path}
    else:
        return {"success": False, "message": "Failed to download media"}


@threaded_tool()
def view_media(
    message_id: str,
    chat_jid: str,
    max_dimension: PreviewDimension = media_preview.DEFAULT_MAX_DIMENSION,
) -> Any:
    """View the media of a WhatsApp message as an image.

    download_media only returns a local file path, which a client without
    filesystem access cannot open. This returns the picture itself instead.
    Videos return their first frame, which is enough to tell what was sent.
    Both are downscaled so a single photo cannot flood the context. Voice notes
    are not images — use transcribe_audio or read the transcript from the
    message content with list_messages.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
        max_dimension: Longest edge of the returned image in pixels (default 1024)

    Returns:
        Image content on success, otherwise a dictionary explaining why not
    """
    try:
        media_preview.validate_max_dimension(max_dimension)
    except media_preview.PreviewError as exc:
        return {"success": False, "message": str(exc)}

    file_path = whatsapp_download_media(message_id, chat_jid)
    if not file_path:
        return {"success": False, "message": "Failed to download media"}

    with tempfile.TemporaryDirectory() as work_dir:
        try:
            data, image_format = media_preview.render_preview(file_path, max_dimension=max_dimension, work_dir=work_dir)
        except media_preview.PreviewError as exc:
            return {"success": False, "message": str(exc), "file_path": file_path}

    return Image(data=data, format=image_format)


@threaded_tool()
def transcribe_audio(message_id: str, chat_jid: str, force: bool = False) -> dict[str, Any]:
    """Transcribe a WhatsApp voice note and return its text.

    Runs whisper.cpp locally by default, or sends audio to the operator's
    configured OpenAI-compatible endpoint. The transcript is also written into
    the message's empty content field, so afterwards it is readable through list_messages by any
    client — including one with no filesystem access — without transcribing
    again.

    Call this for a voice note whose content field is still empty. Requires
    whisper.cpp, FFmpeg, and WHISPER_MODEL for the default provider; alternatively
    configure WHATSAPP_TRANSCRIPTION_PROVIDER=openai_compatible, URL and MODEL.

    Args:
        message_id: The ID of the message containing the voice note
        chat_jid: The JID of the chat containing the message
        force: Transcribe again even when a transcript is already stored

    Returns:
        A dictionary with success status and the transcript
    """
    if not force:
        existing = transcription.stored_transcript(MESSAGES_DB_PATH, message_id, chat_jid)
        if existing:
            return {"success": True, "message": "Transcript already stored", "transcript": existing}

    # WhatsApp expires media server-side after a few weeks, so the file has to
    # be on disk. This is a no-op when the bridge already downloaded it.
    file_path = whatsapp_download_media(message_id, chat_jid)
    if not file_path:
        return {
            "success": False,
            "message": (
                "Could not obtain the audio file. WhatsApp expires media after a while, "
                "so an old voice note may no longer be downloadable."
            ),
        }
    if not transcription.is_audio(file_path):
        return {
            "success": False,
            "message": "This message is not audio. Use download_media instead.",
            "file_path": file_path,
        }

    try:
        provider = transcription.provider_name()
        model = transcription.configured_model(provider)
        with tempfile.TemporaryDirectory() as work_dir:
            text = transcription.transcribe_file(file_path, work_dir, model=model, provider=provider)
    except transcription.TranscriptionError as exc:
        return {"success": False, "message": str(exc)}

    if not transcription.store_transcript(MESSAGES_DB_PATH, message_id, chat_jid, text, model, provider=provider):
        # The words are worth returning even when the row could not be updated,
        # but say so: without the row, list_messages will not show them.
        return {
            "success": True,
            "message": "Transcribed, but the transcript could not be stored on the message row",
            "transcript": text,
        }

    return {
        "success": True,
        "message": "Transcribed",
        "transcript": f"{transcription.label(model, provider)}{text}",
    }


@threaded_tool()
def transcribe_video(
    message_id: str, chat_jid: str, max_frames: int = video.DEFAULT_MAX_FRAMES, force: bool = False
) -> Any:
    """Let the AI watch a WhatsApp video: timestamped speech plus key frames.

    Downloads the video, extracts the audio with ffmpeg, transcribes it with the
    same engine as transcribe_audio (each line prefixed with [mm:ss]) and picks
    up to max_frames key frames by scene change, filled in at even intervals
    for static footage. Returns the transcript followed by each frame as an
    image labelled with its timestamp. The transcript is also stored on the
    message row, so list_messages shows it afterwards; frames are always
    re-extracted. Videos without an audio track return frames only.

    Args:
        message_id: The ID of the message containing the video
        chat_jid: The JID of the chat containing the message
        max_frames: Number of key frames to return, 1 to 16 (default 8)
        force: Transcribe again even when a transcript is already stored

    Returns:
        A list with the transcript text and the labelled frames, or a dictionary explaining the failure
    """
    try:
        video.validate_max_frames(max_frames)
    except video.VideoError as exc:
        return {"success": False, "message": str(exc)}

    file_path = whatsapp_download_media(message_id, chat_jid)
    if not file_path:
        return {"success": False, "message": "Failed to download media. WhatsApp expires old media."}
    if not video.is_video(file_path):
        return {
            "success": False,
            "message": "This message is not a video. Use view_media or transcribe_audio.",
            "file_path": file_path,
        }

    stored = None if force else video.stored_video_transcript(MESSAGES_DB_PATH, message_id, chat_jid)
    try:
        with tempfile.TemporaryDirectory() as work_dir:
            if stored:
                result = video.analyse_frames_only(file_path, work_dir, max_frames)
                transcript_text = stored
            else:
                result = video.analyse(file_path, work_dir, max_frames)
                transcript_text = result["transcript"]
                if transcript_text:
                    provider = transcription.provider_name()
                    video.store_video_transcript(
                        MESSAGES_DB_PATH,
                        message_id,
                        chat_jid,
                        transcript_text,
                        transcription.configured_model(provider),
                    )
    except (video.VideoError, transcription.TranscriptionError) as exc:
        return {"success": False, "message": str(exc), "file_path": file_path}

    header = f"Video of {video.format_time(result['duration'])}."
    if not result["has_audio"]:
        header += " No audio track."
    elif not transcript_text:
        header += " No speech detected."
    parts: list[Any] = [header + ("\n\nTranscript:\n" + transcript_text if transcript_text else "")]
    for moment, data in result["frames"]:
        parts.append(f"Frame at {video.format_time(moment)}")
        parts.append(Image(data=data, format="jpeg"))
    return parts


def shutdown_handler(signum, frame):
    """Handle shutdown signals gracefully to prevent zombie processes."""
    sys.exit(0)


if __name__ == "__main__":
    # Capture before any await — os.getppid() is dynamic.
    parent_pid = os.getppid()
    # Register signal handlers for clean shutdown
    signal.signal(signal.SIGINT, shutdown_handler)
    signal.signal(signal.SIGTERM, shutdown_handler)

    # Resolve the transport first: host/port are only used (and validated) for the
    # network transports, so a bad WHATSAPP_MCP_PORT can't break a stdio launch.
    # The localhost default keeps a remote server unreachable until explicitly opened up.
    try:
        transport = resolve_transport(os.getenv("WHATSAPP_MCP_TRANSPORT"))
        if transport != "stdio":
            mcp.settings.host = resolve_host(os.getenv("WHATSAPP_MCP_HOST"))
            mcp.settings.port = resolve_port(os.getenv("WHATSAPP_MCP_PORT"))
            # stdout is reserved for the protocol on stdio; log startup to stderr.
            print(
                f"WhatsApp MCP server listening on {mcp.settings.host}:{mcp.settings.port} via {transport}",
                file=sys.stderr,
            )
    except ValueError as exc:
        raise SystemExit(str(exc)) from None

    if transport == "stdio":
        install_stdio_parent_watchdog("WHATSAPP_PARENT_WATCHDOG_S", parent_pid=parent_pid)
    mcp.run(transport=transport)
