-- Instagram worker (scraper): session in the database, per-target attempt time.
-- Additive: run before deploying the scraper worker and the admin that read it;
-- the current scraper and admin keep working without it.
--
--   psql -U postgres -d bandung_coffeeshop -f migrations/016_scrape_config.sql
--
-- scrape_config is a key/value store written by the scraper and mission control
-- only. It holds a session secret (IG_COOKIE): the BE never reads it.
--   IG_COOKIE, IG_UA, IG_AV  the Instagram session (admin pastes, the worker
--                            writes the rotated cookie back with compare-and-set
--                            on updated_at, so a fresh paste always wins)
--   IG_STATUS                ok | paused | blocked: <reason> | stale: <reason>
--
-- source_target.last_attempt_at is the last fetch, success or failure. The
-- worker walks the targets in that order; one scrape_run row covers a full pass
-- (finished once every target was attempted after the run's started_at).
-- updated_at can't serve: admin edits (enabled, external_id) bump it too.
\set ON_ERROR_STOP on

begin;

create table scrape_config
(
    key        text
        primary key,
    value      text                    not null,
    updated_at timestamp default now() not null
);

alter table scrape_config
    owner to bdgcafe;

alter table source_target
    add column last_attempt_at timestamp;

update source_target
set last_attempt_at = greatest(last_success_at, updated_at)
where last_success_at is not null
   or last_error is not null;

create index idx_source_target_attempt
    on source_target (source, last_attempt_at nulls first);

commit;
