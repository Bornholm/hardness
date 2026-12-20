# A million sales made up with numpy, summed with pandas, drawn as bars.
# Run it: python3 simulate.py
import time
import numpy as np
import pandas as pd

t0 = time.perf_counter()
rng = np.random.default_rng(7)
n = 1_000_000
cities = ["Paris", "Lyon", "Lille", "Nantes", "Rennes"]
df = pd.DataFrame({
    "city": rng.choice(cities, n, p=[.4, .2, .15, .15, .1]),
    "month": rng.integers(1, 13, n),
    "amount": rng.gamma(2.0, 30.0, n),
})
# A peak in summer, another before Christmas, and a basket for each city.
season = 1 + 0.5 * np.cos((df.month - 7) / 12 * 2 * np.pi) + (df.month == 12)
basket = df.city.map({"Paris": 1.3, "Lyon": 1.0, "Lille": 0.85,
                       "Nantes": 1.1, "Rennes": 0.95})
df["amount"] *= season * basket

by_city = (df.groupby("city").amount
           .agg(sales="count", total="sum", basket="mean")
           .sort_values("total", ascending=False))
by_city["total"] = (by_city.total / 1e6).round(2).astype(str) + " M€"
by_city["basket"] = by_city.basket.round(1)
print(by_city, "\n")

by_month = df.groupby("month").amount.sum()
names = "jan feb mar apr may jun jul aug sep oct nov dec".split()
for month, total in by_month.items():
    bar = "█" * round(30 * total / by_month.max())
    print(f"{names[month - 1]} {bar} {total / 1e6:.1f} M€")

print(f"\n{n:,} sales in {time.perf_counter() - t0:.2f} s")
