# Examples

Each runs in this tab, on the files beside it. Edit them, break them:
the reset button of the Files panel deletes every file and brings
them back.

    cd examples             first, from the home directory
    ./report.sh             revenue by city, with awk and sort
    ./report.sh coffee      the same, for one product
    ./orders.sh             what each customer spent, with jq
    sqlite3 < query.sql     best product of each city, with SQLite
    python3 sales.py        revenue by month and city, with pandas
    python3 simulate.py     a million sales, summed with pandas
    ./backup.sh             the examples in a tar.gz, with tar and file

jq, sqlite3 and Python load the first time a script runs them. The
Control panel decides which of these commands the terminal may run.
