-- migrate:up
CREATE TABLE users (
    id         UUID          NOT NULL,
    name       VARCHAR(100)  NOT NULL,
    avatar_url VARCHAR(2048) NOT NULL DEFAULT '',
    email      VARCHAR(255)  COLLATE utf8mb4_nopad_bin DEFAULT NULL,
    created_at DATETIME(3)   NOT NULL DEFAULT (UTC_TIMESTAMP(3)),

    PRIMARY KEY (id),
    UNIQUE KEY uni_name (name),
    UNIQUE KEY uni_email (email)
) ENGINE = InnoDB, CHARSET = utf8mb4, COLLATE = utf8mb4_uca1400_as_ci;

CREATE TABLE password_credentials (
    user_id          UUID         NOT NULL,
    password_hash    VARCHAR(100) NOT NULL COLLATE utf8mb4_bin,
    created_at       DATETIME(3)  NOT NULL DEFAULT (UTC_TIMESTAMP(3)),
    last_asserted_at DATETIME(3)  DEFAULT NULL,

    PRIMARY KEY (user_id),
    CONSTRAINT fk_password_credentials_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE = InnoDB, CHARSET = utf8mb4, COLLATE = utf8mb4_uca1400_as_ci;

CREATE TABLE external_accounts (
    user_id          UUID          NOT NULL,
    vendor           VARCHAR(20)   NOT NULL COLLATE utf8mb4_bin,
    reference        VARCHAR(255)  NOT NULL COLLATE utf8mb4_bin,
    name             VARCHAR(255)  NOT NULL DEFAULT '',
    avatar_url       VARCHAR(2048) NOT NULL DEFAULT '',
    created_at       DATETIME(3)   NOT NULL DEFAULT (UTC_TIMESTAMP(3)),
    last_asserted_at DATETIME(3)   DEFAULT NULL,

    PRIMARY KEY (user_id, vendor),
    UNIQUE KEY uni_vendor_reference (vendor, reference),
    CONSTRAINT fk_external_accounts_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE = InnoDB, CHARSET = utf8mb4, COLLATE = utf8mb4_uca1400_as_ci;

CREATE TABLE rooms (
    id         UUID         NOT NULL,
    name       VARCHAR(255) NOT NULL,
    created_by UUID         DEFAULT NULL,
    created_at DATETIME(3)  NOT NULL DEFAULT (UTC_TIMESTAMP(3)),

    PRIMARY KEY (id),
    CONSTRAINT fk_rooms_created_by FOREIGN KEY (created_by) REFERENCES users (id) ON DELETE SET NULL
) ENGINE = InnoDB, CHARSET = utf8mb4, COLLATE = utf8mb4_uca1400_as_ci;

CREATE TABLE room_access (
    room_id    UUID        NOT NULL,
    user_id    UUID        NOT NULL,
    created_at DATETIME(3) NOT NULL DEFAULT (UTC_TIMESTAMP(3)),

    PRIMARY KEY (room_id, user_id),
    KEY idx_user_id (user_id),
    CONSTRAINT fk_room_access_room FOREIGN KEY (room_id) REFERENCES rooms (id) ON DELETE CASCADE,
    CONSTRAINT fk_room_access_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE = InnoDB, CHARSET = utf8mb4, COLLATE = utf8mb4_uca1400_as_ci;

CREATE TABLE webhooks (
    user_id    UUID        NOT NULL,
    room_id    UUID        NOT NULL,
    token_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    created_by UUID        DEFAULT NULL,
    created_at DATETIME(3) NOT NULL DEFAULT (UTC_TIMESTAMP(3)),

    PRIMARY KEY (user_id),
    UNIQUE KEY uni_token_hash (token_hash),
    KEY idx_room_id (room_id),
    CONSTRAINT fk_webhooks_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    CONSTRAINT fk_webhooks_room FOREIGN KEY (room_id) REFERENCES rooms (id) ON DELETE CASCADE,
    CONSTRAINT fk_webhooks_created_by FOREIGN KEY (created_by) REFERENCES users (id) ON DELETE SET NULL
) ENGINE = InnoDB, CHARSET = utf8mb4, COLLATE = utf8mb4_uca1400_as_ci;

CREATE TABLE push_subscriptions (
    user_id       UUID        NOT NULL,
    endpoint_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    endpoint      TEXT        NOT NULL,
    subscription  TEXT        NOT NULL,
    created_at    DATETIME(3) NOT NULL DEFAULT (UTC_TIMESTAMP(3)),

    PRIMARY KEY (user_id, endpoint_hash),
    CONSTRAINT fk_push_subscriptions_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
) ENGINE = InnoDB, CHARSET = utf8mb4, COLLATE = utf8mb4_uca1400_as_ci;

-- migrate:down
DROP TABLE push_subscriptions;
DROP TABLE webhooks;
DROP TABLE room_access;
DROP TABLE rooms;
DROP TABLE external_accounts;
DROP TABLE password_credentials;
DROP TABLE users;
