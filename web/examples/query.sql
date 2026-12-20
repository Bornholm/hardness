-- Best product of each city, by revenue.
.mode csv
.import sales.csv sales
.mode column
.headers on
WITH revenue AS (
  SELECT city, product, ROUND(SUM(quantity * price), 2) AS revenue
  FROM sales GROUP BY city, product
)
SELECT city, product, revenue
FROM revenue r
WHERE revenue = (SELECT MAX(revenue) FROM revenue WHERE city = r.city)
ORDER BY revenue DESC;
