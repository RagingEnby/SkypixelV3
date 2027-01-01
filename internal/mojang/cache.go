package mojang

import "container/list"

// orderedPlayers maps cache keys to players and remembers the order in which
// keys were first set, like a Python dict. Setting an existing key keeps its
// place. The cache evicts from the front.
type orderedPlayers struct {
	elements map[string]*list.Element
	order    *list.List
}

type cacheEntry struct {
	key    string
	player *Player
}

func newOrderedPlayers() *orderedPlayers {
	return &orderedPlayers{elements: make(map[string]*list.Element), order: list.New()}
}

func (o *orderedPlayers) len() int { return len(o.elements) }

func (o *orderedPlayers) get(key string) *Player {
	element, ok := o.elements[key]
	if !ok {
		return nil
	}
	return element.Value.(*cacheEntry).player
}

func (o *orderedPlayers) set(key string, player *Player) {
	if element, ok := o.elements[key]; ok {
		element.Value.(*cacheEntry).player = player
		return
	}
	o.elements[key] = o.order.PushBack(&cacheEntry{key: key, player: player})
}

func (o *orderedPlayers) delete(key string) {
	element, ok := o.elements[key]
	if !ok {
		return
	}
	o.order.Remove(element)
	delete(o.elements, key)
}

func (o *orderedPlayers) deleteOldest() {
	if front := o.order.Front(); front != nil {
		o.delete(front.Value.(*cacheEntry).key)
	}
}

// deleteIf removes every entry for which drop returns true.
func (o *orderedPlayers) deleteIf(drop func(player *Player) bool) {
	for element := o.order.Front(); element != nil; {
		next := element.Next()
		entry := element.Value.(*cacheEntry)
		if drop(entry.player) {
			o.order.Remove(element)
			delete(o.elements, entry.key)
		}
		element = next
	}
}
