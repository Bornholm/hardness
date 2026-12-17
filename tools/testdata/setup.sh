mkdir -p d/sub e
printf 'banana\napple\ncherry\napple\n' > fruits
printf '3\n10\n2\n10\n' > nums
printf 'no newline' > nonl
: > empty
printf 'x\n' > d/x
printf 'y\n' > d/sub/y
printf 'h\000\001\t\n\r\033\177\200\377 x' > bin
printf '\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000\000' > zeros
printf '#!/bin/sh\necho hi\n' > script.sh
printf '#!/usr/bin/env python3\nprint(1)\n' > tool.py
printf '{"a": [1, 2]}\n' > data.json
printf '<!DOCTYPE html>\n<html></html>\n' > page.html
printf 'a,b\n1,2\n' > table.csv
printf 'a\r\nb\r\n' > crlf
printf 'caf\303\251\n' > utf8
printf 'caf\351\n' > latin
printf '%%PDF-1.4\n' > doc.pdf
