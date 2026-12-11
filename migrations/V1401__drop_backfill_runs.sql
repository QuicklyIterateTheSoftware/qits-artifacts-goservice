-- The Java service is retired and the backfill is done (qits-3560): the
-- backfill code is gone, so its two tables go too. The block and its
-- history table stay, so this file is recorded like any other.
drop table if exists backfill_item;
drop table if exists backfill_run;
