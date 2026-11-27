"""Let a client see a WhatsApp video: timestamped speech plus key frames."""

import json
import os
import re
import shutil
import sqlite3
import subprocess
import time
from pathlib import Path
from urllib.parse import urlsplit

import requests

import transcription

VIDEO_SUFFIXES = frozenset({".mp4", ".mov", ".mkv", ".webm", ".3gp", ".avi", ".m4v"})
DEFAULT_MAX_FRAMES = 8
MAX_FRAMES_LIMIT = 16
FRAME_MAX_DIMENSION = 768
SCENE_THRESHOLD = "0.3"
FFMPEG_TIMEOUT = 180
MIN_GAP = 1.5


class VideoError(RuntimeError):
    """The video could not be processed, with a reason worth showing the caller."""


def is_video(path: str | Path) -> bool:
    return Path(path).suffix.lower() in VIDEO_SUFFIXES


def validate_max_frames(max_frames: int) -> None:
    if not isinstance(max_frames, int) or isinstance(max_frames, bool) or not 1 <= max_frames <= MAX_FRAMES_LIMIT:
        raise VideoError(f"max_frames must be an integer from 1 to {MAX_FRAMES_LIMIT}")


def _run(command: list[str], timeout: int = FFMPEG_TIMEOUT) -> subprocess.CompletedProcess:
    try:
        return subprocess.run(command, stdin=subprocess.DEVNULL, capture_output=True, check=False, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise VideoError(f"{command[0]} failed ({type(exc).__name__})") from None


def probe(path: Path) -> tuple[float, bool]:
    """Return (duration_seconds, has_audio)."""
    result = _run(
        ["ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type", "-of", "json", str(path)],
        timeout=30,
    )
    if result.returncode != 0:
        raise VideoError("Could not read the video: " + result.stderr.decode(errors="replace").strip()[:200])
    info = json.loads(result.stdout or b"{}")
    duration = float(info.get("format", {}).get("duration") or 0)
    has_audio = any(s.get("codec_type") == "audio" for s in info.get("streams", []))
    return duration, has_audio


def extract_audio(video: Path, work_dir: Path) -> Path:
    destination = work_dir / "audio.wav"
    result = _run(
        ["ffmpeg", "-nostdin", "-v", "error", "-y", "-i", str(video), "-vn", "-ar", "16000", "-ac", "1",
         "-c:a", "pcm_s16le", str(destination)]
    )
    if result.returncode != 0 or not destination.exists():
        raise VideoError("Could not extract the audio: " + result.stderr.decode(errors="replace").strip()[:200])
    return destination


def format_time(seconds: float) -> str:
    total = int(seconds)
    hours, rest = divmod(total, 3600)
    minutes, secs = divmod(rest, 60)
    return f"{hours:d}:{minutes:02d}:{secs:02d}" if hours else f"{minutes:02d}:{secs:02d}"


def transcribe_segments(audio: Path) -> list[dict]:
    """Timestamped segments from the configured OpenAI-compatible endpoint."""
    url = os.getenv("WHATSAPP_TRANSCRIPTION_URL", "").strip()
    parsed = urlsplit(url)
    if parsed.scheme not in {"http", "https"} or not parsed.hostname or parsed.username or parsed.password:
        raise VideoError("Set WHATSAPP_TRANSCRIPTION_URL to a full HTTP(S) transcription endpoint without credentials")
    model = transcription.configured_model("openai_compatible")
    data = {"model": model, "response_format": "verbose_json"}
    lang = os.getenv("WHATSAPP_TRANSCRIPTION_LANGUAGE", "auto").strip()
    if lang and lang != "auto":
        data["language"] = lang
    key = os.getenv("WHATSAPP_TRANSCRIPTION_API_KEY", "").strip()
    headers = {"Authorization": f"Bearer {key}"} if key else {}
    try:
        with requests.Session() as session, audio.open("rb") as handle:
            session.trust_env = False
            response = session.post(
                url, files={"file": (audio.name, handle)}, data=data, headers=headers,
                timeout=(10, transcription.TRANSCRIPTION_TIMEOUT), allow_redirects=False,
            )
        with response:
            if not 200 <= response.status_code < 300:
                raise VideoError(f"Transcription endpoint returned HTTP {response.status_code}")
            payload = response.json()
    except (requests.RequestException, ValueError, OSError) as exc:
        raise VideoError(f"Transcription request failed ({type(exc).__name__})") from None
    segments = payload.get("segments") if isinstance(payload, dict) else None
    if isinstance(segments, list):
        return [s for s in segments if isinstance(s, dict) and str(s.get("text", "")).strip()]
    text = payload.get("text") if isinstance(payload, dict) else None
    if isinstance(text, str) and text.strip():
        return [{"start": 0.0, "end": 0.0, "text": text}]
    return []


def render_transcript(segments: list[dict]) -> str:
    return "\n".join(f"[{format_time(float(s.get('start', 0)))}] {' '.join(str(s['text']).split())}" for s in segments)


def _scale_filter() -> str:
    return f"scale='min({FRAME_MAX_DIMENSION},iw)':'min({FRAME_MAX_DIMENSION},ih)':force_original_aspect_ratio=decrease"


def _extract_at(video: Path, work_dir: Path, times: list[float]) -> list[tuple[float, bytes]]:
    frames: list[tuple[float, bytes]] = []
    for index, moment in enumerate(times):
        destination = work_dir / f"frame_{index:02d}.jpg"
        result = _run(
            ["ffmpeg", "-nostdin", "-v", "error", "-y", "-ss", f"{moment:.2f}", "-i", str(video),
             "-frames:v", "1", "-vf", _scale_filter(), "-q:v", "4", str(destination)],
            timeout=60,
        )
        if result.returncode == 0 and destination.exists():
            frames.append((moment, destination.read_bytes()))
    return frames


def scene_times(video: Path) -> list[float]:
    result = _run(
        ["ffmpeg", "-nostdin", "-v", "info", "-i", str(video), "-an",
         "-vf", f"select='gt(scene,{SCENE_THRESHOLD})',showinfo", "-f", "null", "-"]
    )
    text = result.stderr.decode(errors="replace")
    return [float(m) for m in re.findall(r"pts_time:([0-9.]+)", text)]


def pick_times(scenes: list[float], duration: float, max_frames: int) -> list[float]:
    """First frame, scene changes, then evenly spaced fill, capped at max_frames."""
    safe_end = max(duration - 0.3, 0.0)
    first = round(min(1.0, duration * 0.05), 2)
    chosen = [first]
    for t in scenes:
        if first < t < safe_end and all(abs(t - c) >= MIN_GAP for c in chosen):
            chosen.append(t)
    if len(chosen) > max_frames:
        if max_frames == 1:
            chosen = [first]
        else:
            step = (len(chosen) - 1) / (max_frames - 1)
            chosen = [chosen[round(i * step)] for i in range(max_frames)]
    elif len(chosen) < max_frames and duration > 1:
        target = min(max_frames, max(3, int(duration // 5) + 1))
        for i in range(target):
            if len(chosen) >= target:
                break
            candidate = safe_end * i / max(target - 1, 1)
            if all(abs(candidate - t) > max(MIN_GAP, duration / (target * 2)) for t in chosen):
                chosen.append(candidate)
    return sorted(dict.fromkeys(round(t, 2) for t in chosen))[:max_frames]


def extract_frames(video: Path, work_dir: Path, duration: float, max_frames: int) -> list[tuple[float, bytes]]:
    times = pick_times(scene_times(video), duration, max_frames)
    return _extract_at(video, work_dir, times)


def store_video_transcript(db_path: str, message_id: str, chat_jid: str, text: str, model: str) -> bool:
    content = f"{transcription.TRANSCRIPT_MARKER} (video, whisper {model})]\n{text}"
    for attempt in range(3):
        try:
            connection = sqlite3.connect(db_path, timeout=10)
            try:
                with connection:
                    cursor = connection.execute(
                        "UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ? AND media_type = 'video' "
                        "AND (content IS NULL OR content = '' OR content LIKE ?)",
                        (content, message_id, chat_jid, f"{transcription.TRANSCRIPT_MARKER}%"),
                    )
                    return cursor.rowcount > 0
            finally:
                connection.close()
        except sqlite3.Error:
            time.sleep(2 * (attempt + 1))
    return False


def stored_video_transcript(db_path: str, message_id: str, chat_jid: str) -> str | None:
    try:
        connection = sqlite3.connect(db_path, timeout=10)
        try:
            row = connection.execute(
                "SELECT content FROM messages WHERE id = ? AND chat_jid = ? AND media_type = 'video'",
                (message_id, chat_jid),
            ).fetchone()
        finally:
            connection.close()
    except sqlite3.Error:
        return None
    if row and (row[0] or "").startswith(transcription.TRANSCRIPT_MARKER):
        return row[0]
    return None


def _check_tools() -> None:
    if not (shutil.which("ffmpeg") and shutil.which("ffprobe")):
        raise VideoError("ffmpeg and ffprobe are required")


def analyse(path: str | Path, work_dir: str | Path, max_frames: int) -> dict:
    """Return duration, has_audio, transcript text and frames for a video file."""
    video = Path(path)
    work = Path(work_dir)
    validate_max_frames(max_frames)
    if not video.is_file():
        raise VideoError(f"Video file not found: {video}")
    _check_tools()
    duration, has_audio = probe(video)
    transcript = ""
    if has_audio:
        audio = extract_audio(video, work)
        if transcription.provider_name() == "openai_compatible":
            transcript = render_transcript(transcribe_segments(audio))
        else:
            model = transcription.configured_model("whisper_cpp")
            transcript = transcription.transcribe_file(audio, work, model=model, provider="whisper_cpp")
    frames = extract_frames(video, work, duration, max_frames)
    return {"duration": duration, "has_audio": has_audio, "transcript": transcript, "frames": frames}


def analyse_frames_only(path: str | Path, work_dir: str | Path, max_frames: int) -> dict:
    video = Path(path)
    validate_max_frames(max_frames)
    if not video.is_file():
        raise VideoError(f"Video file not found: {video}")
    _check_tools()
    duration, has_audio = probe(video)
    return {
        "duration": duration,
        "has_audio": has_audio,
        "transcript": "",
        "frames": extract_frames(video, Path(work_dir), duration, max_frames),
    }
