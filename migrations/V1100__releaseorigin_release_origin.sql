-- Which release produced each released version. The SoftwareRelease listener
-- of internal/releaseorigin fills it; GET /artifacts/api/release-origins reads it.
--
-- The same table as the Java service's V11, so its rows can be copied over
-- column by column. The key is what the event names (package_type,
-- package_name, version), not a stored file: every package type qits-ci
-- releases is recorded, and the GC never touches this table.
--
-- Both origin columns may be null (an older event or a manual release has one
-- or none), but not both. A later event fills a null column and never
-- changes a recorded value.
create table release_origin (
    package_type                 varchar(32)   not null,
    package_name                 varchar(1024) not null,
    version                      varchar(128)  not null,
    release_request_qualified_id varchar(255),
    repository_name              varchar(255),
    recorded_at                  timestamptz   not null,
    primary key (package_type, package_name, version),
    constraint ck_release_origin_named
        check (release_request_qualified_id is not null or repository_name is not null)
);
