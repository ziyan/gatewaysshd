CREATE TABLE IF NOT EXISTS "egress_rule" (
    "host" varchar(256) NOT NULL,
    "port" integer NOT NULL CHECK ("port" BETWEEN 1 AND 65535),
    "created_at" timestamp with time zone,
    "created_by" varchar(256),
    PRIMARY KEY ("host", "port")
);
