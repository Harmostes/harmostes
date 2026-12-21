import { loadOrder } from "./orders";

export function main(): void {
  console.log(loadOrder("1").id);
}
