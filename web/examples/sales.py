# Revenue by month and city from sales.csv, with pandas.
# Run it: python3 sales.py
import pandas as pd

sales = pd.read_csv("sales.csv", parse_dates=["date"])
sales["revenue"] = sales.quantity * sales.price
table = sales.pivot_table(index=sales.date.dt.month, columns="city", values="revenue", aggfunc="sum", fill_value=0)
table.index.name = "month"
print(table.round(0).astype(int))
print()
print("Best month:", table.sum(axis=1).idxmax(), "| best city:", table.sum().idxmax())
