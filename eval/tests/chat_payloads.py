"""Chat completion requests and answers shared by test_cache and test_proxy."""

from mnemo_eval import cache

MODEL = "gemini-3.1-flash-lite"
PRICES = cache.Prices({MODEL: {"input": 0.25, "output": 1.50}})
# The system turn of request(); the proxy of the tests forwards only this prompt.
PROMPT = "extract"


def completion(text='{"facts": []}', prompt_tokens=1000, total_tokens=1200, finish_reason="stop"):
    message = {"role": "assistant", "content": text}
    usage = {"prompt_tokens": prompt_tokens, "completion_tokens": total_tokens - prompt_tokens}
    return {
        "model": MODEL,
        "choices": [{"index": 0, "message": message, "finish_reason": finish_reason}],
        "usage": usage | {"total_tokens": total_tokens},
    }


def request(user='{"session_date": "2023-05-20 (Saturday)"}', system=PROMPT, model=MODEL):
    return {
        "model": model,
        "messages": [{"role": "system", "content": system}, {"role": "user", "content": user}],
        "temperature": 0,
        "response_format": {"type": "json_schema", "json_schema": {"name": "facts"}},
    }
