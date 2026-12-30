# Recordings

The GIFs here are rendered from the asciicast files in `casts/`. The gateway in
them is the real one. The vendors behind it are `cmd/fakeupstream`, which speaks
both wire formats and needs no key. Answers are shortened to the fields that
matter and keep the time at which each part arrived. In the fallback one, the
primary really goes down.

`make-casts.py` records the streaming and the fallback ones again:

```bash
make build && go build -o bin/fakeupstream ./cmd/fakeupstream
python3 docs/assets/make-casts.py
```

To re-render after editing a cast:

```bash
agg --font-size 17 --theme asciinema --idle-time-limit 3 --last-frame-duration 6 casts/streaming.cast streaming.gif
```

[`agg`](https://github.com/asciinema/agg) is asciinema's GIF renderer. Keep the
content inside the terminal's row count: a recording that scrolls forces a full
redraw on every frame, which took one of these from 45 KB to 1.7 MB.
