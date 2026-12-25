create table IF NOT EXISTS claims
(
    run_id      bigint      not null,
    player_id   bigint      not null,
    claimed_at  datetime(3) not null,
    pity_before int         not null,
    primary key (run_id, player_id)
);

create table IF NOT EXISTS dungeon_runs
(
    run_id       bigint      not null
        primary key,
    room_id      varchar(32) not null,
    seed         binary(16)  not null,
    rule_version int         not null,
    started_at   datetime(3) not null,
    finished_at  datetime(3) null,
    result       varchar(16) null
);

create table IF NOT EXISTS players
(
    player_id bigint        not null
        primary key,
    pity      int default 0 not null
);

create table IF NOT EXISTS relics
(
    relic_id  bigint auto_increment
        primary key,
    player_id bigint      not null,
    run_id    bigint      not null,
    idx       tinyint     not null,
    quality   varchar(16) not null,
    part      varchar(16) not null,
    key idx_player (player_id),
    unique key uk_claim_idx (run_id, player_id, idx)
);

create table if not exists accounts
(
    player_id     bigint auto_increment primary key,
    username      varchar(32) not null,
    password_hash varchar(60) not null,
    unique key uk_username (username)
) auto_increment = 100000;
