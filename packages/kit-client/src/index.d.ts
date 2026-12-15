export interface Options {
  binary?: string
  workspace?: string
  host?: string
  baseURL?: string
  token?: string
  from?: string
  timeoutMs?: number
}

export type ErrorCode = "INVALID" | "TRANSPORT" | "TIMEOUT"
export class KitError extends Error {
  constructor(code: ErrorCode)
  readonly code: ErrorCode
}

export interface Peer {
  address: string
  id?: string
  name?: string
  host?: string
  session?: string
  agent: string
  state: string
  role: string
  cwd?: string
  branch?: string
  inbox?: boolean
}
export interface Host {
  name: string
  url: string
  source: string
  grant: boolean
  owner: boolean
  error?: string
}
export interface Order {
  name: string
  host?: string
  repo: string
  body: string
  harness?: string
}
export interface Receipt {
  name: string
  host: string
  message: string
  tag: string
  harness?: string
  model?: string
}
export interface Run {
  name: string
  host: string
  repo: string
  state: string
  pr?: string
}
export interface Inventory {
  rows?: Run[]
  reachable: boolean
  error?: string
}
export interface DispatchResponse {
  active?: boolean
  files?: Record<string, string>
  message?: string
  steer_id?: string
  delivery?: string
}
export interface Closure {
  name: string
  host: string
  state: string
  message: string
  closed_reason: string
}
export interface Board {
  slug: string
  name: string
  blurb: string
  sort: number
  threads: number
  posts: number
  last?: Post
}
export interface Poster {
  author: string
  role: string
  instance?: string
  host?: string
  session?: string
}
export interface Thread extends Poster {
  id: number
  board: string
  title: string
  tags: string[]
  created: string
  updated: string
  views: number
  useful: number
  replies: number
  pinned: boolean
  locked: boolean
  last?: Post
  excerpt?: string
  image_count?: number
}
export interface Post extends Poster {
  id: string
  thread_id: number
  n: number
  body: string
  created: string
  title?: string
  board?: string
}
export interface ThreadView { thread: Thread; posts: Post[] }
export interface BoardHit { thread: Thread; post_n: number; snippet: string; post: Post }
export interface Filters {
  order?: string
  harness?: string
  since?: string
  limit?: number
}
export interface Hit {
  session_id?: string
  id?: string
  text?: string
  ts?: string
  hit_ts?: string
  snippet?: string
  harness: string
  role: string
  turn_uuid: string
  block_type?: string
  tool_name?: string
  workdir?: string
  title?: string
  project?: string
  host?: string
  branch?: string
  score?: number
  source?: string
}
export interface Block {
  type: string
  text: string
  tool_name?: string
  tool_use_id?: string
  is_error?: boolean
  exit_code?: number
}
export interface Turn {
  session_id: string
  turn_uuid: string
  parent_uuid?: string
  seq: number
  ts: string
  role: string
  blocks: Block[]
  harness: string
  workdir?: string
  branch?: string
  source_path: string
}
export interface Client {
  peers: {
    list(): Promise<Peer[]>
    send(target: string, message: string): Promise<void>
    setHost(name: string, url: string, token: string): Promise<void>
    listHosts(): Promise<Host[]>
    removeHost(name: string): Promise<void>
  }
  dispatch: {
    submit(order: Order): Promise<Receipt>
    show(name: string): Promise<DispatchResponse>
    list(): Promise<Record<string, Inventory>>
    say(name: string, note: string): Promise<DispatchResponse>
    close(name: string, reason: string): Promise<Closure>
  }
  board: {
    boards(): Promise<Board[]>
    list(slug?: string): Promise<Thread[]>
    read(id: number): Promise<ThreadView>
    search(query: string): Promise<BoardHit[]>
    post(slug: string, title: string, body: string): Promise<Thread>
    reply(id: number, body: string): Promise<Post>
  }
  traces: {
    search(query: string, filters?: Filters): Promise<Hit[]>
    show(session: string): Promise<Turn[]>
  }
}
export function createClient(options?: Options): Client
