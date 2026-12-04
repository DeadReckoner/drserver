-- Migration: message reactions and direct replies (drserver#128)
--
-- messages.reply_to_message_id points a reply at an earlier message in the
-- same thread (the backend checks "same thread"; the FK only checks that the
-- message exists). If the original is hard-deleted the reply keeps its
-- content and the pointer is cleared.
--
-- message_reactions holds at most one reaction per user per message: the
-- primary key (message_id, user_id) is what prevents duplicates. Setting a
-- reaction is an upsert; removing one is a DELETE.

alter table public.messages
  add column reply_to_message_id uuid null
  references public.messages(message_id) on delete set null;

create index messages_reply_to_message_id_idx
  on public.messages (reply_to_message_id)
  where reply_to_message_id is not null;

create table public.message_reactions (
  message_id uuid not null references public.messages(message_id) on delete cascade,
  user_id    uuid not null references public.users(user_id)       on delete cascade,
  reaction   text not null check (reaction in ('thumbs_up','heart','laugh','exclamation','question')),
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now(),
  primary key (message_id, user_id)
);

-- Reverse lookup for the user_id FK (account deletion cascade).
create index message_reactions_user_id_idx on public.message_reactions (user_id);

-- Internal table: only the Go backend (DATABASE_URL) reads and writes it.
-- RLS on with no policies, so anon/authenticated are default-deny
-- (same approach as user_blocks).
alter table public.message_reactions enable row level security;

grant select, insert, update, delete, references, trigger, truncate
    on table public.message_reactions to anon;
grant select, insert, update, delete, references, trigger, truncate
    on table public.message_reactions to authenticated;
grant select, insert, update, delete, references, trigger, truncate
    on table public.message_reactions to service_role;

comment on table public.message_reactions is 'One reaction per user per message (thumbs_up, heart, laugh, exclamation, question).';
comment on column public.messages.reply_to_message_id is 'Message in the same thread that this message replies to; NULL if not a reply or the original was deleted.';
