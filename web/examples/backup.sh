#!/bin/sh
# Packs the examples into an archive, then checks what it holds.
cd "$(dirname "$0")"
tar -czf /tmp/examples.tar.gz *.csv *.json *.sh *.py *.sql README.md
ls -l /tmp/examples.tar.gz
tar -tzf /tmp/examples.tar.gz | wc -l
file /tmp/examples.tar.gz
