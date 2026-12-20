#!/bin/sh
# What each customer spent, from orders.json, with jq.
cd "$(dirname "$0")"
jq -r '
  [.orders[] | {customer, total: ([.items[] | .quantity * .price] | add)}]
  | group_by(.customer)
  | map({customer: .[0].customer, orders: length, spent: (map(.total) | add * 100 | round / 100)})
  | sort_by(-.spent)[]
  | "\(.customer)\t\(.orders) orders\t\(.spent) €"' orders.json
