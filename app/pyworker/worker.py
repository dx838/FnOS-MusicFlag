#!/usr/bin/env python3
"""Local inference worker for MusicFlag.

Protocol: one JSON object per line over a Unix domain socket.
Commands: ping, shutdown, classify, read_tags, write_tags, clear_tags, restore_tags.
"""

import json
import os
import socket
import subprocess
import sys
import time

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "vendor"))

import numpy as np
import onnxruntime as ort
from mutagen import File as MutagenFile
from mutagen.flac import FLAC
from mutagen.id3 import ID3, TCON, TXXX
from mutagen.mp4 import MP4
from mutagen.oggvorbis import OggVorbis

SESSIONS = {}


def log(msg):
    print(msg, file=sys.stderr, flush=True)


def session(path):
    if path not in SESSIONS:
        if not os.path.exists(path):
            raise FileNotFoundError(path)
        opts = ort.SessionOptions()
        opts.intra_op_num_threads = 1
        opts.inter_op_num_threads = 1
        SESSIONS[path] = ort.InferenceSession(
            path, sess_options=opts, providers=["CPUExecutionProvider"]
        )
        log(f"loaded model: {path}")
    return SESSIONS[path]


def decode_pcm(path, ffmpeg, sr=16000, seconds=4.0, start=0.0):
    if not ffmpeg or not os.path.exists(ffmpeg):
        raise FileNotFoundError(f"ffmpeg: {ffmpeg}")
    cmd = [
        ffmpeg, "-v", "error", "-ss", str(start), "-i", path,
        "-t", str(seconds), "-f", "f32le", "-ac", "1", "-ar", str(sr), "pipe:1",
    ]
    raw = subprocess.check_output(cmd, stderr=subprocess.PIPE)
    return np.frombuffer(raw, dtype="<f4").astype(np.float32)


def fit(audio, target):
    if len(audio) == target:
        return audio
    if len(audio) > target:
        return audio[:target]
    return np.pad(audio, (0, target - len(audio)))


def softmax(x):
    x = np.asarray(x, dtype=np.float32)
    e = np.exp(x - np.max(x))
    return e / np.sum(e)


def infer(model_path, audio, sr):
    sess = session(model_path)
    inp = sess.get_inputs()[0]
    dim = inp.shape[-1]
    target = int(dim) if isinstance(dim, int) and dim > 0 else len(audio)
    data = fit(audio, target)
    out = sess.run(None, {inp.name: data[None, :]})[0]
    return np.asarray(out).reshape(-1)


def load_json(path, fallback=None):
    try:
        with open(path, "r", encoding="utf-8") as fh:
            return json.load(fh)
    except Exception:
        return fallback


def mel_filterbank(sr=16000, n_fft=400, n_mels=80):
    freqs = np.linspace(0, sr / 2, n_fft // 2 + 1)
    mel = 2595.0 * np.log10(1.0 + freqs / 700.0)
    points = np.linspace(mel[0], mel[-1], n_mels + 2)
    hz = 700.0 * (10.0 ** (points / 2595.0) - 1.0)
    banks = np.zeros((n_mels, n_fft // 2 + 1), dtype=np.float32)
    for i in range(n_mels):
        left, center, right = hz[i], hz[i + 1], hz[i + 2]
        for j, f in enumerate(freqs):
            if left <= f <= center:
                banks[i, j] = (f - left) / max(center - left, 1e-6)
            elif center < f <= right:
                banks[i, j] = (right - f) / max(right - center, 1e-6)
    return banks


def log_mel(audio, sr=16000, n_fft=400, hop=160, n_mels=80, frames=400):
    audio = fit(audio, hop * (frames - 1) + n_fft)
    window = np.hanning(n_fft).astype(np.float32)
    spectrum = np.abs(np.stack([
        np.fft.rfft(audio[i:i + n_fft] * window)
        for i in range(0, len(audio) - n_fft + 1, hop)
    ], axis=0)).T
    banks = mel_filterbank(sr, n_fft, n_mels)
    features = (10.0 * np.log10(np.maximum(banks @ (spectrum ** 2), 1e-10))).T.astype(np.float32)
    return fit(features.reshape(-1), n_mels * frames).reshape(1, frames, n_mels)


def duration_seconds(path):
    try:
        audio = MutagenFile(path)
        length = getattr(getattr(audio, "info", None), "length", 0)
        return float(length) if length and length > 0 else 0.0
    except Exception:
        return 0.0


SEG_COUNT = 3
SEG_SECONDS = 15.0
EDGE_HEAD_RATIO = 0.18  # 开头（前奏）避让约 18%，时长越长避让越多
EDGE_HEAD_MAX = 50.0    # 开头避让超长歌曲封顶，避免可取样区间过窄
EDGE_TAIL_RATIO = 0.08  # 结尾（收尾）避让约 8%，收尾较短无需过多避让
EDGE_TAIL_MAX = 30.0    # 结尾避让超长歌曲封顶，避免可取样区间过窄
SVD_SINGING_THRESHOLD = 0.5


def margins(duration, limit):
    """返回 (开头避让, 结尾避让)：开头随时长线性增长并封顶 50s，
    结尾固定 8% 并封顶 30s；首尾之和超过可用区间时等比压缩，保证短歌取样区间不崩。"""
    head = min(duration * EDGE_HEAD_RATIO, EDGE_HEAD_MAX)
    tail = min(duration * EDGE_TAIL_RATIO, EDGE_TAIL_MAX)
    total = head + tail
    if total > limit:
        scale = limit / total
        head *= scale
        tail *= scale
    return head, tail


def segment_starts(duration):
    """固定取 3 段起点（避开首尾），保证同一文件重复识别结果稳定。"""
    limit = duration - SEG_SECONDS
    if limit <= 0:
        return [0.0 for _ in range(SEG_COUNT)]
    head, tail = margins(duration, limit)
    span = max(limit - head - tail, 0.0)
    return [head + span * ratio for ratio in (0.15, 0.5, 0.85)]


def recheck_start(duration):
    """纯音乐疑似误判时额外取样的起点，避开已用的 15%/50%/85% 位置。"""
    limit = duration - SEG_SECONDS
    if limit <= 0:
        return 0.0
    head, tail = margins(duration, limit)
    span = max(limit - head - tail, 0.0)
    return head + span * 0.30


def load_segments(path, ffmpeg, sr=16000):
    """按固定位置取 3 段 15 秒片段（避开首尾），一次性读入内存复用，减少磁盘读取。"""
    duration = duration_seconds(path)
    starts = segment_starts(duration if duration > 0 else 30.0)
    segs = [decode_pcm(path, ffmpeg, sr, SEG_SECONDS, s) for s in starts]
    return starts, segs, duration


def avg_probs(probs_list):
    return np.mean(np.stack(probs_list, axis=0), axis=0)


def coef_value(coefs, key):
    """读取维度系数；非法值或超出合理范围时按 1.0 处理。"""
    try:
        v = float((coefs or {}).get(key, 1.0))
    except (TypeError, ValueError):
        return 1.0
    return v if 0.1 <= v <= 3.0 else 1.0


INSTRUMENT_MAP = {
    "acoustic guitar": "guitar", "electric guitar": "guitar",
    "electro guitar": "guitar", "bass guitar": "guitar", "guitar": "guitar",
    "drum set": "percussion", "drumset": "percussion", "drums": "percussion",
    "hi hats": "percussion", "hi hat": "percussion", "percussion": "percussion",
    "flute": "flute",
    "trumpet": "wind", "saxophone": "wind", "wind": "wind",
    "keyboard": "piano", "piano": "piano",
    "violin": "strings", "viola": "strings", "cello": "strings", "strings": "strings",
    "orchestra": "orchestra",
    "electronic": "electronic", "synthesizer": "electronic", "synth": "electronic",
}


def normalize_label(name):
    """模型标签常带下划线、连字符或大小写差异，统一成小写空格分隔。"""
    return " ".join(str(name).replace("_", " ").replace("-", " ").lower().split())


def instrument_code(name):
    return INSTRUMENT_MAP.get(normalize_label(name), "other")


def svd_scores(models, segs, coef=1.0):
    """返回每段原始/缩放后的 P(歌唱人声)；模型缺失时返回空列表。"""
    model = os.path.join(models, "svd", "model.onnx")
    if not os.path.exists(model):
        return [], []
    cfg = load_json(os.path.join(models, "svd", "config.json"), {})
    temperature = float(cfg.get("temperature", 1.0))
    sess = session(model)
    inp = sess.get_inputs()[0]
    raw_scores, adj_scores = [], []
    for seg in segs:
        features = log_mel(seg)
        logits = np.asarray(sess.run(None, {inp.name: features})[0]).reshape(-1)
        if len(logits) < 4:
            continue
        raw_scores.append(float(softmax(logits / temperature)[2]))
        adj_scores.append(float(softmax(logits * coef / temperature)[2]))
    return raw_scores, adj_scores


LID_MAP = {
    "zh": "zh", "cmn": "zh", "yue": "zh", "en": "en", "ja": "ja", "ko": "ko",
}


def run_lid(models, segs, coef=1.0, weights=None):
    model = os.path.join(models, "lid", "model.onnx")
    labels = load_json(os.path.join(models, "lid", "labels.json"), [])
    probs_list = [softmax(infer(model, seg, 16000) * coef) for seg in segs]
    stacked = np.stack(probs_list, axis=0)
    # 按各段 SVD 人声概率加权投票，人声越强的片段对语种判定影响越大
    if weights and len(weights) == len(probs_list) and sum(weights) > 0:
        probs = np.average(stacked, axis=0, weights=weights)
    else:
        probs = np.mean(stacked, axis=0)
    idx = int(np.argmax(probs))
    entry = labels[idx] if idx < len(labels) else {}
    if isinstance(entry, dict):
        name = str(entry.get("code") or entry.get("label") or "").lower().split("-")[0]
    else:
        name = str(entry).lower().split("-")[0]
    return LID_MAP.get(name, "other"), float(probs[idx])


BPM_BOUNDARIES = (80.0, 105.0, 130.0)


def estimate_tempo(seg, sr=16000, frame=1024, hop=160):
    """用谱通量自相关估计 BPM；返回 (bpm, 峰值显著度)，无法估计时为 0。"""
    if seg.size < frame + hop * 4:
        return 0.0, 0.0
    count = 1 + (seg.size - frame) // hop
    idx = np.arange(frame)[None, :] + hop * np.arange(count)[:, None]
    window = np.hanning(frame).astype(np.float32)
    frames = seg[idx] * window
    spectrum = np.abs(np.fft.rfft(frames, axis=1))
    flux = np.maximum(np.diff(spectrum, axis=0), 0.0).sum(axis=1)
    flux = flux - flux.mean()
    if not np.any(flux > 0):
        return 0.0, 0.0
    ac = np.correlate(flux, flux, mode="full")[len(flux) - 1:]
    if ac[0] <= 0:
        return 0.0, 0.0
    fps = sr / hop
    min_lag = max(1, int(round(fps * 60.0 / 200.0)))
    max_lag = min(len(ac) - 1, int(round(fps * 60.0 / 60.0)))
    if max_lag <= min_lag:
        return 0.0, 0.0
    peak = int(np.argmax(ac[min_lag:max_lag + 1])) + min_lag
    strength = float(max(ac[peak], 0.0) / ac[0])
    # 搜索范围已限定 60–200 BPM，不再做倍频折叠，避免把慢板误抬成中速
    return 60.0 * fps / peak, strength


def rhythm_confidence(bpms, bpm):
    """置信度由 BPM 与分档边界的距离、两段估计的一致性共同决定。"""
    if bpm <= 0:
        return 0.30
    margin = min(abs(bpm - b) for b in BPM_BOUNDARIES) / 25.0
    margin = min(margin, 1.0)
    valid = [v for v in bpms if v > 0]
    if len(valid) >= 2:
        spread = abs(valid[0] - valid[1]) / bpm
        agree = max(0.0, 1.0 - spread / 0.15)
    else:
        agree = 0.5
    return round(min(0.90, 0.45 + 0.30 * margin + 0.15 * agree), 4)


def run_rhythm(segs):
    bpms, rms_list = [], []
    for seg in segs:
        if seg.size == 0:
            continue
        bpm, _ = estimate_tempo(seg)
        if bpm > 0:
            bpms.append(bpm)
        rms_list.append(float(np.sqrt(np.mean(seg ** 2))))
    if not bpms:
        return "mid", 0.30
    bpm = float(np.median(bpms))
    rms = float(np.mean(rms_list)) if rms_list else 0.0
    if bpm < 80.0:
        code = "slow"
    elif bpm < 105.0:
        code = "mid"
    elif bpm < 130.0:
        code = "upbeat"
    else:
        code = "energetic"
    # 高能量且接近舞曲速度时归入强劲动感
    if code == "upbeat" and bpm >= 118.0 and rms >= 0.10:
        code = "energetic"
    return code, rhythm_confidence(bpms, bpm)


def run_instrument(models, segs, coef=1.0):
    model = os.path.join(models, "instrument", "model_int8.onnx")
    cfg = load_json(os.path.join(models, "instrument", "config.json"), {})
    probs_list = [softmax(infer(model, seg, 16000) * coef) for seg in segs]
    probs = avg_probs(probs_list)
    labels = cfg.get("id2label") or {}
    merged = {}
    for idx, prob in enumerate(probs):
        code = instrument_code(labels.get(str(idx), labels.get(idx, "other")))
        merged[code] = merged.get(code, 0.0) + float(prob)
    ranked = sorted(merged.items(), key=lambda item: item[1], reverse=True)
    if not ranked:
        return "other", 0.0, []
    top3 = [{"code": code, "confidence": round(value, 6)} for code, value in ranked[:3]]
    return ranked[0][0], float(ranked[0][1]), top3


MOOD_DEFAULT = ["happy", "relaxed", "sad", "energetic"]
MOOD_ALIASES = {
    "happy": "happy", "party": "happy",
    "relaxed": "relaxed", "calm": "relaxed", "acoustic": "relaxed",
    "sad": "sad",
    "energetic": "energetic", "aggressive": "energetic",
    "neutral": "neutral",
}


def mood_codes(models):
    """优先读取模型自带的 id2label；缺失时沿用历史 4 类顺序。"""
    cfg = load_json(os.path.join(models, "mood", "config.json"), {})
    labels = cfg.get("id2label") or {}
    codes = []
    for idx in range(len(labels)):
        codes.append(MOOD_ALIASES.get(normalize_label(labels.get(str(idx), "")), "neutral"))
    return codes or MOOD_DEFAULT


def run_mood(models, ffmpeg, path, starts, coef=1.0):
    model = os.path.join(models, "mood", "mert_emotion_int8.onnx")
    start = starts[1] if len(starts) > 1 else starts[0]
    raw = infer(model, decode_pcm(path, ffmpeg, 24000, SEG_SECONDS, start), 24000)
    if raw.size >= 4:
        probs = softmax(raw[:4] * coef)
        codes = mood_codes(models)
        idx = int(np.argmax(probs))
        code = codes[idx] if idx < len(codes) else "neutral"
        conf = float(probs[idx])
        # Top1 太弱时视为未落入任何情绪簇
        if conf < 0.40:
            return "neutral", conf
        return code, conf
    if raw.size >= 2:
        valence, arousal = float(raw[0]), float(raw[1])
        if not 0.0 <= valence <= 1.0:
            valence = float(1.0 / (1.0 + np.exp(-valence)))
        if not 0.0 <= arousal <= 1.0:
            arousal = float(1.0 / (1.0 + np.exp(-arousal)))
        if arousal < 0.4:
            return "relaxed", 0.6
        if valence > 0.6:
            return "happy", 0.6
        if valence < 0.4:
            return "sad", 0.6
        return "energetic", 0.6
    return "neutral", 0.3


# 歌词语言判定：按字符数占比取主导语言，避免个别汉字/英文单词误判


def _is_hangul(o):
    return 0xAC00 <= o <= 0xD7A3 or 0x1100 <= o <= 0x11FF or 0x3130 <= o <= 0x318F


def _is_kana(o):
    return 0x3040 <= o <= 0x30FF


def _is_han(o):
    return 0x3400 <= o <= 0x4DBF or 0x4E00 <= o <= 0x9FFF or 0xF900 <= o <= 0xFAFF


def _is_latin(o):
    return (0x41 <= o <= 0x5A) or (0x61 <= o <= 0x7A)


LRC_META = ("ti", "ar", "al", "by", "offset", "re", "ve", "length")


def lrc_text_lines(path):
    """解析 lrc：优先取带时间戳的歌词行（同一时间戳只保留第一行，排除译文）；
    没有时间戳的纯文本歌词退回按行读取，跳过 [ti:] 等元数据行。"""
    timed, plain = [], []
    seen = set()
    try:
        with open(path, "r", encoding="utf-8", errors="ignore") as fh:
            for raw in fh:
                raw = raw.strip()
                if not raw:
                    continue
                ts, rest, ok = None, raw, True
                while rest.startswith("["):
                    end = rest.find("]")
                    if end < 0:
                        ok = False
                        break
                    tag = rest[1:end]
                    if tag and (tag[0].isdigit() or tag[0] in "+-"):
                        if ts is None:
                            ts = tag
                        rest = rest[end + 1:].strip()
                    elif tag.split(":")[0].strip().lower() in LRC_META:
                        ok = False  # [ti:]/[ar:] 等元数据行，整行跳过
                        break
                    else:
                        rest = rest[end + 1:].strip()
                if not ok or not rest:
                    continue
                if ts:
                    if ts not in seen:
                        seen.add(ts)
                        timed.append(rest)
                else:
                    plain.append(rest)
    except OSError:
        return []
    return timed or plain


def _lyric_confidence(count, total):
    ratio = count / max(total, 1)
    return round(min(0.95, 0.70 + 0.25 * min(ratio * 2.0, 1.0)), 4)


def language_from_lines(lines):
    """按字符数占比判定主导语言，避免歌词里个别汉字或英文单词造成误判。"""
    counts = {"ko": 0, "ja": 0, "zh": 0, "en": 0}
    for text in lines:
        for ch in text:
            o = ord(ch)
            if _is_hangul(o):
                counts["ko"] += 1
            elif _is_kana(o):
                counts["ja"] += 1
            elif _is_han(o):
                counts["zh"] += 1
            elif _is_latin(o):
                counts["en"] += 1
    total = sum(counts.values())
    if total == 0:
        return None, 0.0
    if counts["ko"] >= 4 and counts["ko"] / total >= 0.10:
        return "ko", _lyric_confidence(counts["ko"], total)
    if counts["ja"] >= 4 and counts["ja"] / total >= 0.08:
        return "ja", _lyric_confidence(counts["ja"], total)
    # 中英混排时，汉字达到一定占比即按中文处理，避免英文副歌/译名反客为主
    latin_total = counts["zh"] + counts["en"]
    if counts["zh"] >= 4 and latin_total and counts["zh"] / latin_total >= 0.30:
        return "zh", _lyric_confidence(counts["zh"], total)
    if counts["en"]:
        return "en", _lyric_confidence(counts["en"], total)
    if counts["zh"]:
        return "zh", _lyric_confidence(counts["zh"], total)
    return None, 0.0


LYRIC_TYPE_CONFIDENCE = 0.75
LYRIC_MIN_LINES = 10
LYRIC_MIN_CHARS = 30


def credible_lyrics(lines):
    """可信歌词以时间轴行数为主、字符数仅排除短文本：至少 10 行、30 个文字字符。"""
    if len(lines) < LYRIC_MIN_LINES:
        return False
    count = 0
    for text in lines:
        for ch in text:
            o = ord(ch)
            if _is_hangul(o) or _is_kana(o) or _is_han(o) or _is_latin(o):
                count += 1
                if count >= LYRIC_MIN_CHARS:
                    return True
    return False


def classify(req):
    path = req["audio_path"]
    ffmpeg = req.get("ffmpeg") or os.environ.get("MC_FFMPEG", "ffmpeg")
    models = req.get("models_dir") or os.path.join(os.path.dirname(__file__), "models")
    coefs = req.get("coefs") or {}
    starts, segs, duration = load_segments(path, ffmpeg)
    main_segs = [segs[0], segs[-1]]
    type_coef = coef_value(coefs, "type")
    lrc_lines = lrc_text_lines(os.path.splitext(path)[0] + ".lrc")

    # 优先用可信歌词判有声并跳过 SVD；无可信歌词时才做音频人声识别
    if credible_lyrics(lrc_lines):
        vocals = True
        type_raw, type_adj = [], []
        type_conf = LYRIC_TYPE_CONFIDENCE
        type_source = "lyrics"
    else:
        type_raw, type_adj = svd_scores(models, main_segs, type_coef)
        vocals = bool(type_raw) and max(type_raw) > SVD_SINGING_THRESHOLD
        # 置信度取判定类别的概率：有声取 P(人声)，纯音乐取 1-P(人声)
        if type_adj:
            type_conf = max(type_adj) if vocals else max(0.0, 1.0 - max(type_adj))
        else:
            type_conf = 0.0
        type_source = "svd" if type_raw else "svd-missing"
    result = {
        "ok": True,
        "req_id": req.get("req_id", ""),
        "file_id": req.get("file_id", ""),
        "duration": duration,
        "music_type": "vocal" if vocals else "instrumental",
        "confidence": round(type_conf, 6),
        "candidates": {
            "svd": type_source,
            "type_source": type_source,
            "svd_confidence": round(max(type_adj), 6) if type_adj else 0.0,
            "type_confidence": round(type_conf, 6),
        },
        "original_genre": genre_list(path),
        "dimension_confidence": {"type": round(type_conf, 6)},
    }

    # 判为纯音乐但存在可解析歌词时，额外取一段音频复检，降低漏判有声音乐的概率
    if not vocals and lrc_lines:
        extra = decode_pcm(path, ffmpeg, 16000, SEG_SECONDS, recheck_start(duration))
        extra_raw, extra_adj = svd_scores(models, [extra], type_coef)
        extra_p = max(extra_raw) if extra_raw else 0.0
        result["candidates"]["recheck"] = {
            "reason": "lyrics",
            "singing_probability": round(extra_p, 6),
        }
        if extra_p > SVD_SINGING_THRESHOLD:
            vocals = True
            type_raw += extra_raw
            type_adj += extra_adj
            type_conf = max(type_adj)
            result["music_type"] = "vocal"
            result["dimension_confidence"]["type"] = round(type_conf, 6)
            result["candidates"]["type_confidence"] = round(type_conf, 6)

    # 乐器、情绪、节奏对两类都识别；仅语言限定为有声音乐
    result["instrument"], inst_conf, inst_top = run_instrument(
        models, main_segs, coef_value(coefs, "instrument"))
    result["mood"], mood_conf = run_mood(models, ffmpeg, path, starts, coef_value(coefs, "mood"))
    result["rhythm"], rhythm_conf = run_rhythm(main_segs)
    result["candidates"]["instrument_top3"] = inst_top
    result["dimension_confidence"].update({
        "instrument": round(inst_conf, 6),
        "mood": round(mood_conf, 6),
        "rhythm": round(rhythm_conf, 6),
    })
    confidences = [type_conf, inst_conf, mood_conf, rhythm_conf]
    if vocals:
        language, language_source = "", "audio"
        if lrc_lines:
            language, lid_conf = language_from_lines(lrc_lines)
            if language:
                language_source = "lyrics"
        if not language:
            weights = type_raw[:len(main_segs)]
            language, lid_conf = run_lid(models, main_segs, coef_value(coefs, "language"), weights)
        result["language"] = language or "other"
        result["dimension_confidence"]["language"] = round(lid_conf, 6)
        result["candidates"]["language_source"] = language_source
        confidences.append(lid_conf)
    else:
        p_vocal = max(type_adj) if type_adj else 0.0
        result["dimension_confidence"]["language"] = round(-p_vocal, 6)
        confidences.append(1.0 - p_vocal)
    result["confidence"] = round(min(confidences), 6)
    return result


def genre_list(audio):
    try:
        tags = MutagenFile(audio)
        if tags is None:
            return []
        id3 = tags.tags if isinstance(getattr(tags, "tags", None), ID3) else (tags if isinstance(tags, ID3) else None)
        if id3 is not None:
            frame = id3.get("TCON")
            return list(frame.text) if frame is not None else []
        if isinstance(tags, (FLAC, OggVorbis)):
            value = tags.get("GENRE", [])
        elif isinstance(tags, MP4):
            value = tags.get("\u00a9gen", [])
        else:
            value = tags.get("genre", [])
        if isinstance(value, str):
            return [value]
        return [v.decode("utf-8") if isinstance(v, bytes) else str(v) for v in value]
    except Exception:
        return []


def _split_genres(items):
    """把 Genre 值拆开：兼容本应用此前写入的 `A; B; C` 单字符串形式。"""
    parts = []
    for item in items:
        for part in str(item).split(";"):
            part = part.strip()
            if part and part not in parts:
                parts.append(part)
    return parts


def _join_genres(values):
    return "; ".join(str(v) for v in values if str(v).strip())


def set_genre(audio, values):
    tags = MutagenFile(audio)
    if tags is None:
        raise ValueError("unsupported audio format")
    if getattr(tags, "tags", None) is None and hasattr(tags, "add_tags"):
        tags.add_tags()
    id3 = tags.tags if isinstance(getattr(tags, "tags", None), ID3) else (tags if isinstance(tags, ID3) else None)
    if id3 is not None:
        id3.delall("TCON")
        if values:
            # ffmpeg 等播放器只读取 TCON 的第一个值，多个 Genre 需拼接为单值
            id3.add(TCON(encoding=3, text=[_join_genres(values)]))
    elif isinstance(tags, (FLAC, OggVorbis)):
        tags["GENRE"] = list(values)
    elif isinstance(tags, MP4):
        # 同理，MP4 的 ©genr 数组 ffmpeg 只取第一个，需拼接为单值
        tags["\u00a9gen"] = [_join_genres(values)] if values else []
    else:
        tags["genre"] = [_join_genres(values)] if values else []
    tags.save()


def _merge_genres(original, managed, scope, values, other):
    """只更新封闭字典标签；other 为 None 时保留其它标签，否则按用户编辑结果更新。"""
    managed_values = set(scope) | set(managed)
    kept = []
    for value in _split_genres(original):
        normalized = value[3:] if value.startswith("MC-") else value
        if value.startswith("MC-") or normalized in managed_values:
            continue
        kept.append(value)

    if other is not None:
        requested = []
        for value in other:
            value = str(value).strip()
            normalized = value[3:] if value.startswith("MC-") else value
            if (not value or value.startswith("MC-") or normalized in managed_values
                    or value in requested):
                continue
            requested.append(value)
        allowed = set(requested)
        kept = [value for value in kept if value in allowed]
        kept.extend(value for value in requested if value not in kept)

    merged = list(kept)
    owned = []
    for value in values:
        if value and value not in merged:
            merged.append(value)
            owned.append(value)
    return merged, owned, kept


def write_genre(audio, values, file_id, managed, scope, other):
    original = genre_list(audio)
    merged, owned, other = _merge_genres(original, managed, scope, values, other)
    set_genre(audio, merged)

    tags = MutagenFile(audio)
    if tags is not None:
        try:
            if getattr(tags, "tags", None) is None and hasattr(tags, "add_tags"):
                tags.add_tags()
            id3 = tags.tags if isinstance(getattr(tags, "tags", None), ID3) else (tags if isinstance(tags, ID3) else None)
            if id3 is not None:
                id3.delall("TXXX:MC_FILE_ID")
                id3.add(TXXX(encoding=3, desc="MC_FILE_ID", text=[file_id]))
            elif isinstance(tags, (FLAC, OggVorbis)):
                tags["MC_FILE_ID"] = [file_id]
            elif isinstance(tags, MP4):
                tags["----:com.fnos.musicclassifier:MC_FILE_ID"] = [file_id.encode("utf-8")]
            else:
                tags["MC_FILE_ID"] = [file_id]
            tags.save()
        except Exception as exc:
            log(f"tag save warning: {exc}")
    return original, owned, other


def clear_genre(audio, managed, scope):
    original = genre_list(audio)
    merged, _, _ = _merge_genres(original, managed, scope, [], None)
    set_genre(audio, merged)
    return original


def restore_genre(audio, values):
    set_genre(audio, values)


def handle(req):
    cmd = req.get("cmd")
    if cmd == "classify":
        return classify(req)
    if cmd == "read_tags":
        return {"ok": True, "original_genre": genre_list(req["audio_path"])}
    if cmd == "write_tags":
        original, managed, other = write_genre(
            req["audio_path"], req.get("values", []), req.get("file_id", ""),
            req.get("managed_genre", []), req.get("managed_scope", []),
            req.get("other_genre"))
        return {"ok": True, "original_genre": original,
                "managed_genre": managed, "other_genre": other}
    if cmd == "clear_tags":
        return {"ok": True, "original_genre": clear_genre(
            req["audio_path"], req.get("managed_genre", []), req.get("managed_scope", []))}
    if cmd == "restore_tags":
        restore_genre(req["audio_path"], req.get("values", []))
        return {"ok": True}
    return {"ok": False, "error": f"unknown cmd: {cmd}"}


def main():
    sock_path = sys.argv[1] if len(sys.argv) > 1 else "/tmp/musicclassify.sock"
    idle_timeout = int(sys.argv[2]) if len(sys.argv) > 2 else 600
    if os.path.exists(sock_path):
        os.unlink(sock_path)
    server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    server.bind(sock_path)
    server.listen(1)
    # accept 阻塞等待连接，最长等到空闲超时：空闲期间零唤醒（无 1 秒轮询），
    # 超时醒来即检查空闲并退出；新连接到达时 accept 立即返回，不影响响应。
    server.settimeout(max(1.0, float(idle_timeout)))
    last_used = time.monotonic()
    log(f"worker ready: {sock_path}")
    try:
        while True:
            if time.monotonic() - last_used >= idle_timeout:
                log("worker idle timeout")
                break
            try:
                conn, _ = server.accept()
            except socket.timeout:
                continue
            with conn:
                conn.settimeout(60.0)
                try:
                    raw = b""
                    while b"\n" not in raw:
                        chunk = conn.recv(65536)
                        if not chunk:
                            break
                        raw += chunk
                    line = raw.split(b"\n", 1)[0]
                    if not line:
                        continue
                    req = json.loads(line.decode("utf-8"))
                    last_used = time.monotonic()
                    if req.get("ping") is True:
                        conn.sendall(b'{"pong":true}\n')
                        continue
                    if req.get("cmd") == "shutdown":
                        conn.sendall(b'{"ok":true,"cmd":"shutdown"}\n')
                        break
                    resp = handle(req)
                    conn.sendall((json.dumps(resp, ensure_ascii=False) + "\n").encode("utf-8"))
                except Exception as exc:
                    log(f"worker error: {exc}")
                    payload = json.dumps({"ok": False, "error": str(exc)}, ensure_ascii=False)
                    try:
                        conn.sendall((payload + "\n").encode("utf-8"))
                    except OSError:
                        pass
    finally:
        server.close()
        try:
            os.unlink(sock_path)
        except FileNotFoundError:
            pass


if __name__ == "__main__":
    main()
