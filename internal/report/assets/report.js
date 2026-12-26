// Shows what a bar means when it is pointed at or reached with the keyboard. The
// same is in the label of the bar, and the numbers are in the table below.
(() => {
  const tip = document.createElement("div");
  tip.className = "tip";
  tip.hidden = true;
  document.body.append(tip);
  const show = (bar) => {
    const [head, ...rest] = bar.getAttribute("aria-label").split("\n");
    tip.replaceChildren();
    const strong = document.createElement("strong");
    strong.textContent = rest.pop() ?? "";
    tip.append(strong, ...[head, ...rest].map((line) => {
      const p = document.createElement("p");
      p.textContent = line;
      return p;
    }));
    tip.hidden = false;
    const box = bar.getBoundingClientRect();
    const left = Math.min(Math.max(8, box.left), innerWidth - tip.offsetWidth - 8);
    const above = box.top - tip.offsetHeight - 8;
    tip.style.left = `${left + scrollX}px`;
    tip.style.top = `${(above > 0 ? above : box.bottom + 8) + scrollY}px`;
  };
  const hide = () => { tip.hidden = true; };
  for (const bar of document.querySelectorAll(".bar")) {
    bar.addEventListener("pointerenter", () => show(bar));
    bar.addEventListener("pointerleave", hide);
    bar.addEventListener("focus", () => show(bar));
    bar.addEventListener("blur", hide);
  }
  addEventListener("keydown", (e) => { if (e.key === "Escape") hide(); });
})();
