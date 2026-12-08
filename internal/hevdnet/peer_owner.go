package hevdnet

const (
	PeerReadPath  = "/v1/peers/read"
	PeerStatePath = "/v1/peers/state"
	PeerInboxPath = "/v1/peers/inbox"
	PeerChatPath  = "/v1/peers/chat"
	OwnerHeader   = "X-Hev-Owner"
	MaxPeerLines  = 500
)

type PeerTarget struct {
	Target string `json:"target"`
}

type PeerReadRequest struct {
	PeerTarget
	Lines int `json:"lines,omitempty"`
}

type PeerText struct {
	Target string `json:"target,omitempty"`
	Text   string `json:"text"`
}

type PeerState struct {
	State       string `json:"state"`
	Incarnation string `json:"recipient_incarnation,omitempty"`
	Found       bool   `json:"found"`
}

type PeerInboxRequest struct {
	PeerTarget
	Peek       bool `json:"peek,omitempty"`
	All        bool `json:"all,omitempty"`
	CurrentAll bool `json:"current_all,omitempty"`
	Pending    bool `json:"pending,omitempty"`
	Count      bool `json:"count,omitempty"`
	JSON       bool `json:"json,omitempty"`
	Limit      int  `json:"limit,omitempty"`
}

type PeerChatRequest struct {
	Label    string            `json:"label"`
	History  string            `json:"history,omitempty"`
	Delivery *PeerChatDelivery `json:"delivery,omitempty"`
}

type PeerChatDelivery struct {
	Thread  PeerChatThread `json:"thread"`
	From    string         `json:"from"`
	Desc    string         `json:"desc"`
	Message string         `json:"message"`
	To      []string       `json:"to"`
}

type PeerChatThread struct {
	ID        string                    `json:"id"`
	Title     string                    `json:"title"`
	Created   float64                   `json:"created"`
	CreatedBy string                    `json:"created_by"`
	Members   map[string]PeerChatMember `json:"members"`
}

type PeerChatMember struct {
	Joined      float64 `json:"joined"`
	Left        float64 `json:"left"`
	Incarnation string  `json:"recipient_incarnation"`
}
