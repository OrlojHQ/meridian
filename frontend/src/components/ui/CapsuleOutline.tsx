// Opposing half paths let both ends close together. The unanimated drawing
// is complete, including when motion is reduced or startup was already live.
export function CapsuleOutline() {
  return (
    <svg className="capsule-outline" viewBox="0 0 200 108" fill="none" aria-hidden="true">
      <path pathLength="1" d="M100 7 H146 A47 47 0 0 1 146 101 H100" />
      <path pathLength="1" d="M100 101 H54 A47 47 0 0 1 54 7 H100" />
    </svg>
  );
}
