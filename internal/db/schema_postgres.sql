CREATE EXTENSION IF NOT EXISTS "uuid-ossp" WITH SCHEMA public;
CREATE TABLE public.chat_clears (
    "chatId" uuid NOT NULL,
    "userId" uuid NOT NULL,
    "clearedAt" timestamp without time zone NOT NULL,
    hidden boolean DEFAULT true NOT NULL
);
CREATE TABLE public.chat_users (
    "chatId" uuid NOT NULL,
    "userId" uuid NOT NULL,
    last_delivered_seq bigint DEFAULT '0'::bigint NOT NULL,
    last_read_seq bigint DEFAULT '0'::bigint NOT NULL
);
CREATE TABLE public.chats (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    title character varying(255),
    "isGroup" boolean DEFAULT false NOT NULL,
    last_seq bigint DEFAULT '0'::bigint NOT NULL,
    "createdAt" timestamp without time zone DEFAULT now() NOT NULL,
    "updatedAt" timestamp without time zone DEFAULT now() NOT NULL
);
CREATE TABLE public.contacts (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "ownerId" uuid NOT NULL,
    "contactId" uuid NOT NULL,
    "createdAt" timestamp without time zone DEFAULT now() NOT NULL
);
CREATE TABLE public.messages (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "chatId" uuid NOT NULL,
    seq bigint NOT NULL,
    "senderId" uuid NOT NULL,
    text text NOT NULL,
    "isSystem" boolean DEFAULT false NOT NULL,
    "createdAt" timestamp without time zone DEFAULT now() NOT NULL
);
CREATE TABLE public.refresh_tokens (
    "tokenHash" character varying NOT NULL,
    "userId" uuid NOT NULL,
    "expiresAt" timestamp without time zone NOT NULL
);
CREATE TABLE public.server_identity (
    id integer NOT NULL,
    "privateKey" text NOT NULL
);
CREATE TABLE public.sessions (
    id character varying NOT NULL,
    "userId" uuid,
    "isOnline" boolean DEFAULT false NOT NULL,
    "lastSeen" timestamp without time zone,
    "createdAt" timestamp without time zone DEFAULT now() NOT NULL,
    "updatedAt" timestamp without time zone DEFAULT now() NOT NULL
);
CREATE TABLE public.users (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    username character varying NOT NULL,
    email character varying NOT NULL,
    "passwordHash" character varying NOT NULL,
    "displayName" character varying NOT NULL,
    "displayNameNorm" character varying,
    "isVerified" boolean DEFAULT false NOT NULL,
    "colorCode" character varying,
    "createdAt" timestamp without time zone DEFAULT now() NOT NULL,
    "updatedAt" timestamp without time zone DEFAULT now() NOT NULL
);
ALTER TABLE ONLY public.chats
    ADD CONSTRAINT "PK_0117647b3c4a4e5ff198aeb6206" PRIMARY KEY (id);
ALTER TABLE ONLY public.messages
    ADD CONSTRAINT "PK_18325f38ae6de43878487eff986" PRIMARY KEY (id);
ALTER TABLE ONLY public.chat_clears
    ADD CONSTRAINT "PK_1b42b544ad60f354cf37ee05bb7" PRIMARY KEY ("chatId", "userId");
ALTER TABLE ONLY public.sessions
    ADD CONSTRAINT "PK_3238ef96f18b355b671619111bc" PRIMARY KEY (id);
ALTER TABLE ONLY public.chat_users
    ADD CONSTRAINT "PK_51b91938d79c98cb1f05dc1ce9e" PRIMARY KEY ("chatId", "userId");
ALTER TABLE ONLY public.users
    ADD CONSTRAINT "PK_a3ffb1c0c8416b9fc6f907b7433" PRIMARY KEY (id);
ALTER TABLE ONLY public.contacts
    ADD CONSTRAINT "PK_b99cd40cfd66a99f1571f4f72e6" PRIMARY KEY (id);
ALTER TABLE ONLY public.refresh_tokens
    ADD CONSTRAINT "PK_c25bc63d248ca90e8dcc1d92d06" PRIMARY KEY ("tokenHash");
ALTER TABLE ONLY public.server_identity
    ADD CONSTRAINT "PK_f41910ddace8e8465243a5d5353" PRIMARY KEY (id);
ALTER TABLE ONLY public.contacts
    ADD CONSTRAINT "UQ_00a7829a55d313af701a0423f19" UNIQUE ("ownerId", "contactId");
ALTER TABLE ONLY public.users
    ADD CONSTRAINT "UQ_31daa51074a24fcfcee3c4f08b2" UNIQUE ("displayName");
ALTER TABLE ONLY public.users
    ADD CONSTRAINT "UQ_7f1eaadd304b9ae0856625d9337" UNIQUE ("displayNameNorm");
ALTER TABLE ONLY public.users
    ADD CONSTRAINT "UQ_97672ac88f789774dd47f7c8be3" UNIQUE (email);
ALTER TABLE ONLY public.users
    ADD CONSTRAINT "UQ_fe0bb3f6520ee0469504521e710" UNIQUE (username);
CREATE INDEX "IDX_080a8a9184fde75b9bff47907e" ON public.chat_users USING btree ("userId");
CREATE INDEX "IDX_2db9cf2b3ca111742793f6c37c" ON public.messages USING btree ("senderId");
CREATE UNIQUE INDEX "IDX_5d8be5d07ab3047fe81c10bf8e" ON public.messages USING btree ("chatId", seq);
CREATE INDEX "IDX_610102b60fea1455310ccd299d" ON public.refresh_tokens USING btree ("userId");
CREATE INDEX "IDX_83b97b11d762f45e73f75698ed" ON public.chat_users USING btree ("chatId");
ALTER TABLE ONLY public.chat_users
    ADD CONSTRAINT "FK_080a8a9184fde75b9bff47907e3" FOREIGN KEY ("userId") REFERENCES public.users(id) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE ONLY public.contacts
    ADD CONSTRAINT "FK_270a85b7f2d4b6821dc7642e6a8" FOREIGN KEY ("ownerId") REFERENCES public.users(id);
ALTER TABLE ONLY public.messages
    ADD CONSTRAINT "FK_2db9cf2b3ca111742793f6c37ce" FOREIGN KEY ("senderId") REFERENCES public.users(id);
ALTER TABLE ONLY public.contacts
    ADD CONSTRAINT "FK_2f2eeb268dcaf6e7f1c2176949f" FOREIGN KEY ("contactId") REFERENCES public.users(id);
ALTER TABLE ONLY public.messages
    ADD CONSTRAINT "FK_36bc604c820bb9adc4c75cd4115" FOREIGN KEY ("chatId") REFERENCES public.chats(id);
ALTER TABLE ONLY public.sessions
    ADD CONSTRAINT "FK_57de40bc620f456c7311aa3a1e6" FOREIGN KEY ("userId") REFERENCES public.users(id);
ALTER TABLE ONLY public.refresh_tokens
    ADD CONSTRAINT "FK_610102b60fea1455310ccd299de" FOREIGN KEY ("userId") REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.chat_users
    ADD CONSTRAINT "FK_83b97b11d762f45e73f75698ed6" FOREIGN KEY ("chatId") REFERENCES public.chats(id) ON UPDATE CASCADE ON DELETE CASCADE;
ALTER TABLE ONLY public.chat_clears
    ADD CONSTRAINT "FK_8a3c1226a16a83437cf28533491" FOREIGN KEY ("userId") REFERENCES public.users(id) ON DELETE CASCADE;
ALTER TABLE ONLY public.chat_clears
    ADD CONSTRAINT "FK_c5516025b3c93dccb091da14c11" FOREIGN KEY ("chatId") REFERENCES public.chats(id) ON DELETE CASCADE;
