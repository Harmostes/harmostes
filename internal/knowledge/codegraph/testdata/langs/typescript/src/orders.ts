export interface Order {
  id: string;
}

export function loadOrder(id: string): Order {
  return { id };
}
