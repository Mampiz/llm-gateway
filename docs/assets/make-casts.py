#!/usr/bin/env python3
"""Records streaming.cast and fallback.cast against a real gateway.

    make build && go build -o bin/fakeupstream ./cmd/fakeupstream
    python3 docs/assets/make-casts.py

The gateway is the real one. The vendors behind it are cmd/fakeupstream, so it
costs nothing and needs no key. Answers are shortened to the fields that matter
and keep the time at which each one arrived.
"""
import json
import os
import subprocess
import time
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
CASTS = os.path.join(ROOT, "docs/assets/casts")
KEY, GW = "gw_recordingkey", "http://127.0.0.1:18080"
PROMPT = "\x1b[1;36m~/llm-gateway\x1b[0m \x1b[1;32m$\x1b[0m "
QUESTION = "explain what a gateway does"


class Cast:
    def __init__(self, title: str, height: int) -> None:
        self.now, self.events, self.title, self.height = 0.4, [], title, height

    def show(self, text: str, wait: float = 0.0) -> None:
        self.now += wait
        self.events.append([round(self.now, 3), "o", text])

    def type(self, text: str, prompt: str = PROMPT) -> None:
        self.show(prompt)
        for char in text:
            self.show(char, 0.028)
        self.show("\r\n", 0.3)

    def save(self, name: str) -> None:
        header = {"version": 2, "width": 98, "height": self.height, "timestamp": 0,
                  "env": {"TERM": "xterm-256color", "SHELL": "/bin/bash"}, "title": self.title}
        with open(os.path.join(CASTS, name), "w", encoding="utf-8") as out:
            for line in [header, *self.events]:
                out.write(json.dumps(line) + "\n")


def ask(body: dict | None, path: str = "/v1/chat/completions"):
    data = json.dumps(body).encode() if body else None
    return urllib.request.urlopen(urllib.request.Request(GW + path, data, {
        "Content-Type": "application/json", "Authorization": f"Bearer {KEY}"}), timeout=30)


def yellow(value) -> str:
    return f"\x1b[1;33m{json.dumps(value)}\x1b[0m"


def streaming() -> None:
    cast, more = Cast("streaming through llm-gateway", 15), "  \x1b[1;32m>\x1b[0m "
    cast.type("curl -N localhost:8080/v1/chat/completions \\")
    cast.type('-H "Authorization: Bearer $KEY" \\', more)
    cast.type("""-d '{"model":"claude-sonnet-5","stream":true,""", more)
    cast.type(f"""     "messages":[{{"role":"user","content":"{QUESTION}"}}]}}'""", more)
    last = time.monotonic()
    answer = ask({"model": "claude-sonnet-5", "stream": True,
                  "messages": [{"role": "user", "content": QUESTION}]})
    for raw in answer:
        line = raw.decode().strip()
        if not line.startswith("data: "):
            continue
        arrived = time.monotonic()
        wait, last = arrived - last, arrived
        if line == "data: [DONE]":
            cast.show("\x1b[1;32mdata: [DONE]\x1b[0m\r\n", wait)
            continue
        choice = json.loads(line[6:])["choices"][0]
        if choice["delta"].get("content"):
            text = yellow(choice["delta"]["content"])
            cast.show(f'data: {{"choices":[{{"delta":{{"content":{text}}}}}]}}\r\n', wait)
        elif choice.get("finish_reason"):
            reason = json.dumps(choice["finish_reason"])
            cast.show('\x1b[2mdata: {"choices":[{"delta":{},"finish_reason":' + reason + '}]}\x1b[0m\r\n', wait)
        else:
            last = arrived - wait
    cast.show(PROMPT)
    cast.save("streaming.cast")


def fallback(openai: subprocess.Popen) -> None:
    cast = Cast("automatic fallback", 19)
    command = """curl -s $GW/v1/chat/completions -d '{"model":"gpt-4o-mini",...}'"""

    def request(content: str) -> None:
        cast.type(command)
        start = time.monotonic()
        got = json.load(ask({"model": "gpt-4o-mini", "messages": [{"role": "user", "content": content}]}))
        text = json.dumps(got["choices"][0]["message"]["content"])
        cast.show(f'{{"model":{yellow(got["model"])},"choices":[{{"message":{{"content":{text}}}}}]}}\r\n',
                  time.monotonic() - start)

    cast.show("\x1b[2m# OpenAI is healthy\x1b[0m\r\n")
    request("hello")
    cast.show("\r\n\x1b[2m# now it goes down\x1b[0m\r\n", 2)
    cast.type("kill $OPENAI_UPSTREAM")
    openai.terminate()
    openai.wait()
    cast.show("\r\n\x1b[2m# same request, same model name, nothing changed on the client\x1b[0m\r\n", 1.2)
    request("hello")
    cast.show("\x1b[1;32m  ^ answered by the fallback, model rewritten for the other vendor\x1b[0m\r\n")
    for _ in range(5):  # enough failures to open the circuit
        ask({"model": "gpt-4o-mini", "messages": [{"role": "user", "content": "hello"}]}).read()
    cast.show("\r\n", 2.5)
    cast.type("curl -s $GW/healthz | jq .circuits")
    circuits = json.load(ask(None, "/healthz"))["circuits"]
    assert circuits["openai"] == "open", circuits
    cast.show(f'{{\r\n  "anthropic": \x1b[1;32m"{circuits["anthropic"]}"\x1b[0m,\r\n'
              f'  "openai": \x1b[1;31m"{circuits["openai"]}"\x1b[0m'
              "        \x1b[2m# out of rotation, not being hammered\x1b[0m\r\n}\r\n", 0.3)
    cast.show(PROMPT)
    cast.save("fallback.cast")


def main() -> None:
    fake = os.path.join(ROOT, "bin/fakeupstream")
    openai = subprocess.Popen([fake, "-addr", ":19001"], stderr=subprocess.DEVNULL)
    anthropic = subprocess.Popen([fake, "-addr", ":19002", "-token-delay", "260ms"], stderr=subprocess.DEVNULL)
    gateway = subprocess.Popen([os.path.join(ROOT, "bin/gateway")], stderr=subprocess.DEVNULL, env={
        **os.environ, "GATEWAY_ADDR": ":18080", "GATEWAY_LOG_LEVEL": "error",
        "GATEWAY_API_KEYS": f"demo:{KEY}", "GATEWAY_FALLBACK_MODELS": "gpt-4o-mini:claude-sonnet-5",
        "OPENAI_API_KEY": "sk-fake", "OPENAI_BASE_URL": "http://127.0.0.1:19001/v1",
        "ANTHROPIC_API_KEY": "sk-fake", "ANTHROPIC_BASE_URL": "http://127.0.0.1:19002/v1"})
    try:
        for _ in range(40):
            try:
                ask(None, "/healthz")
                break
            except OSError:
                time.sleep(0.25)
        streaming()
        fallback(openai)
    finally:
        for process in (gateway, anthropic, openai):
            process.terminate()


if __name__ == "__main__":
    main()
