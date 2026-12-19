// The terminal of the demo: xterm.js draws it, LineEditor reads the command
// line. hardness runs whole scripts, not a TTY, so the line is edited here
// and handed to the shell once Enter is pressed.
import { FitAddon } from "./vendor/xterm/addon-fit.mjs";
import { Terminal } from "./vendor/xterm/xterm.mjs";

const HISTORY_KEY = "hardness-demo:history";
const HISTORY_MAX = 200;

const RESET = "\x1b[0m";
const RED = "\x1b[31m";
const DIM = "\x1b[2m";

// visibleLength is the number of columns text takes, escape sequences apart.
const visibleLength = (text) => text.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, "").length;

export class LineEditor {
  #term;
  #fit;
  #buffer = "";
  #cursor = 0;
  // The row of the cursor, counted from the row of the prompt.
  #row = 0;
  #history;
  // Where up and down are in the history; history.length is the line being typed.
  #at;
  #draft = "";
  #running = false;
  // True when the last text written ended a line.
  #atLineStart = true;
  #run;
  #interrupt;
  #complete;

  // run(line) runs a command line and resolves when it is done. interrupt()
  // stops the one running. complete(line, cursor) resolves to null or to
  // { line, cursor, candidates }.
  constructor(element, { run, interrupt, complete, touch = false }) {
    this.#run = run;
    this.#interrupt = interrupt;
    this.#complete = complete;
    this.cwd = "~";
    try {
      this.#history = JSON.parse(localStorage.getItem(HISTORY_KEY)) ?? [];
    } catch {
      this.#history = [];
    }
    this.#at = this.#history.length;
    this.#term = new Terminal({
      convertEol: true,
      cursorBlink: !touch,
      // Touch screens type through the input below the terminal.
      disableStdin: touch,
      fontFamily: 'ui-monospace, "Cascadia Mono", "JetBrains Mono", Menlo, Consolas, monospace',
      fontSize: touch ? 13 : 14,
      scrollback: 5000,
      theme: {
        background: "#14161a",
        foreground: "#d8dde4",
        cursor: "#e8b45a",
        selectionBackground: "#3b4250",
        black: "#14161a",
        red: "#ef6b6b",
        green: "#8fcf7a",
        yellow: "#e8b45a",
        blue: "#6fa8f0",
        magenta: "#c792ea",
        cyan: "#6fd0d0",
        white: "#d8dde4",
        brightBlack: "#6b7380",
      },
    });
    this.#fit = new FitAddon();
    this.#term.loadAddon(this.#fit);
    this.#term.open(element);
    this.#fit.fit();
    new ResizeObserver(() => {
      // A hidden panel has no size to fit to.
      if (element.offsetWidth > 0) this.#fit.fit();
    }).observe(element);
    this.#term.onData((data) => this.#onData(data));
  }

  focus() {
    this.#term.focus();
  }

  get running() {
    return this.#running;
  }

  // setCwd changes the directory the prompt shows, and draws the prompt
  // again when it waits for a line.
  setCwd(cwd) {
    if (cwd === this.cwd) return;
    this.cwd = cwd;
    if (!this.#running && !this.#atLineStart) this.#redraw();
  }

  // write prints what a script prints. stream is "stdout" or "stderr".
  write(text, stream = "stdout") {
    if (!text) return;
    this.#term.write(stream === "stderr" ? RED + text + RESET : text);
    this.#atLineStart = text.endsWith("\n");
  }

  // notice prints a line of the page itself, between two commands or while
  // one runs.
  notice(text) {
    if (!this.#atLineStart) this.#term.write("\r\n");
    this.#term.write(DIM + text + RESET + "\r\n");
    this.#atLineStart = true;
  }

  prompt() {
    if (!this.#atLineStart) {
      // As zsh does: show that the output did not end its line.
      this.#term.write(DIM + "⏎" + RESET + "\r\n");
    }
    this.#buffer = "";
    this.#cursor = 0;
    this.#row = 0;
    this.#at = this.#history.length;
    this.#draft = "";
    this.#term.write(this.#promptText());
    this.#atLineStart = false;
  }

  // submit runs line as if it was typed, from the touch input.
  submit(line) {
    if (this.#running) return;
    this.#buffer = line;
    this.#cursor = line.length;
    this.#redraw();
    this.#enter();
  }

  // ctrlC interrupts the command running, or drops the line being typed.
  ctrlC() {
    if (this.#running) {
      this.#term.write(DIM + "^C" + RESET);
      this.#interrupt();
      return;
    }
    this.#term.write(DIM + "^C" + RESET + "\r\n");
    this.#atLineStart = true;
    this.prompt();
  }

  // historyStep returns the line one step back (-1) or forward (+1) in the
  // history, from the touch input whose text is current.
  historyStep(direction, current) {
    if (this.#at === this.#history.length) this.#draft = current;
    this.#at = Math.min(this.#history.length, Math.max(0, this.#at + direction));
    return this.#at === this.#history.length ? this.#draft : this.#history[this.#at];
  }

  // completeLine completes text for the touch input, printing the
  // candidates when there are several.
  async completeLine(text) {
    const done = await this.#complete(text, text.length);
    if (!done) return text;
    if (done.candidates?.length > 1) this.#showCandidates(done.candidates, text);
    return done.line;
  }

  #promptText() {
    return `\x1b[32mhardness\x1b[0m:\x1b[34m${this.cwd}\x1b[0m$ `;
  }

  #onData(data) {
    if (this.#running) {
      if (data === "\x03") this.ctrlC();
      return;
    }
    switch (data) {
      case "\r":
        return this.#enter();
      case "\x7f":
      case "\b":
        if (this.#cursor > 0) {
          this.#buffer = this.#buffer.slice(0, this.#cursor - 1) + this.#buffer.slice(this.#cursor);
          this.#cursor--;
          this.#redraw();
        }
        return;
      case "\x1b[3~":
        if (this.#cursor < this.#buffer.length) {
          this.#buffer = this.#buffer.slice(0, this.#cursor) + this.#buffer.slice(this.#cursor + 1);
          this.#redraw();
        }
        return;
      case "\x1b[D":
        return this.#moveTo(this.#cursor - 1);
      case "\x1b[C":
        return this.#moveTo(this.#cursor + 1);
      case "\x1b[H":
      case "\x1bOH":
      case "\x01":
        return this.#moveTo(0);
      case "\x1b[F":
      case "\x1bOF":
      case "\x05":
        return this.#moveTo(this.#buffer.length);
      case "\x1b[A":
        return this.#replace(this.historyStep(-1, this.#buffer));
      case "\x1b[B":
        return this.#replace(this.historyStep(1, this.#buffer));
      case "\x03":
        return this.ctrlC();
      case "\x0c":
        this.#term.clear();
        return this.#redraw();
      case "\x15":
        this.#buffer = this.#buffer.slice(this.#cursor);
        this.#cursor = 0;
        return this.#redraw();
      case "\x0b":
        this.#buffer = this.#buffer.slice(0, this.#cursor);
        return this.#redraw();
      case "\x17": {
        const before = this.#buffer.slice(0, this.#cursor).replace(/\S+\s*$/, "");
        this.#buffer = before + this.#buffer.slice(this.#cursor);
        this.#cursor = before.length;
        return this.#redraw();
      }
      case "\t":
        return void this.#tab();
    }
    if (/[\r\n]/.test(data)) {
      // A paste of several lines runs as one script.
      const text = data.replace(/\r\n?/g, "\n").replace(/\n+$/, "");
      this.#insert(text);
      return this.#enter();
    }
    // Other escape sequences and control characters do nothing.
    if (data.startsWith("\x1b")) return;
    const text = data.replace(/[\x00-\x1f\x7f]/g, "");
    if (text) this.#insert(text);
  }

  #insert(text) {
    this.#buffer = this.#buffer.slice(0, this.#cursor) + text + this.#buffer.slice(this.#cursor);
    this.#cursor += text.length;
    this.#redraw();
  }

  #replace(line) {
    this.#buffer = line;
    this.#cursor = line.length;
    this.#redraw();
  }

  #moveTo(cursor) {
    this.#cursor = Math.max(0, Math.min(this.#buffer.length, cursor));
    this.#redraw();
  }

  // redraw writes the prompt and the line again, over what was there, and
  // puts the cursor back. A line of several rows is cleared from its first.
  #redraw() {
    const cols = this.#term.cols;
    const prompt = this.#promptText();
    const start = visibleLength(prompt);
    // A pasted script shows on one line, its newlines as ↵.
    const shown = this.#buffer.replaceAll("\n", "↵");
    let out = "";
    if (this.#row > 0) out += `\x1b[${this.#row}A`;
    out += "\r\x1b[J" + prompt + shown;
    const end = start + shown.length;
    // At the last column the cursor waits to wrap: make it wrap now, so that
    // the rows counted below are those of the screen.
    if (end > 0 && end % cols === 0) out += " \b";
    const at = start + this.#cursor;
    const up = Math.floor(end / cols) - Math.floor(at / cols);
    if (up > 0) out += `\x1b[${up}A`;
    out += `\x1b[${(at % cols) + 1}G`;
    this.#term.write(out);
    this.#row = Math.floor(at / cols);
  }

  async #enter() {
    const line = this.#buffer;
    this.#moveTo(this.#buffer.length);
    this.#term.write("\r\n");
    this.#atLineStart = true;
    if (!line.trim()) return this.prompt();
    if (this.#history.at(-1) !== line) {
      this.#history.push(line);
      this.#history.splice(0, this.#history.length - HISTORY_MAX);
      try {
        localStorage.setItem(HISTORY_KEY, JSON.stringify(this.#history));
      } catch {
        // A full storage only costs the history of the next visit.
      }
    }
    this.#running = true;
    try {
      await this.#run(line);
    } catch (err) {
      this.write(`${err.message}\n`, "stderr");
    } finally {
      this.#running = false;
    }
    this.prompt();
  }

  async #tab() {
    const line = this.#buffer;
    const done = await this.#complete(line, this.#cursor);
    // The line changed while the candidates were looked up.
    if (!done || this.#buffer !== line || this.#running) return;
    if (done.candidates?.length > 1) this.#showCandidates(done.candidates, null);
    this.#buffer = done.line;
    this.#cursor = done.cursor;
    this.#redraw();
  }

  // showCandidates lists the completions under the line, then draws the
  // prompt again with the line, or with text for the touch input.
  #showCandidates(candidates, text) {
    this.#moveTo(this.#buffer.length);
    const width = Math.max(...candidates.map((c) => c.length)) + 2;
    const perRow = Math.max(1, Math.floor(this.#term.cols / width));
    let out = "\r\n";
    candidates.forEach((c, i) => {
      out += c.padEnd(width);
      if ((i + 1) % perRow === 0 && i + 1 < candidates.length) out += "\r\n";
    });
    this.#term.write(out + "\r\n");
    this.#row = 0;
    if (text !== null) {
      this.#atLineStart = true;
      this.prompt();
    } else {
      this.#redraw();
    }
  }
}
