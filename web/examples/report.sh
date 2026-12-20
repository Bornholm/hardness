#!/bin/sh
# Revenue by city from sales.csv, with awk and sort.
# Run it: ./report.sh   or   ./report.sh coffee   for one product only.
cd "$(dirname "$0")"
product=${1:-}

echo "Revenue by city${product:+, $product only}"
tail -n +2 sales.csv |
  awk -F, -v product="$product" '
    product == "" || $3 == product { revenue[$2] += $4 * $5; units[$2] += $4 }
    END { for (city in revenue) print revenue[city], units[city], city }' |
  sort -rn |
  awk '
    BEGIN { printf "%-8s %6s %10s\n", "city", "units", "revenue" }
    { printf "%-8s %6d %10.2f\n", $3, $2, $1; total += $1 }
    END { printf "%-8s %6s %10.2f\n", "total", "", total }'
